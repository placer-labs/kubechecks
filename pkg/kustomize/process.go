package kustomize

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/yaml"
)

var ErrUnexpectedFilename = errors.New("kustomization file must be called kustomization.yaml")

// Dependency is a file or directory that a kustomization uses. Path is where
// it is in the repository. PackagePath is where kustomize looks for it in a
// package that holds the repository's files but not its symlinks. The two
// differ below a directory reached through a symlink: kustomize resolves such
// a directory to its target before following the "../" paths in it, while the
// package keeps the linked content at the link's path.
type Dependency struct {
	Path        string
	PackagePath string
}

// ProcessKustomizationFile processes a kustomization file and returns all the
// files and directories it references, as paths in the repository. The
// symlinks followed to reach those directories are included as files, so
// that retargeting one counts as a change.
func ProcessKustomizationFile(sourceFS fs.FS, relKustomizationPath string) (files, dirs []string, err error) {
	fileDeps, dirDeps, links, err := process(sourceFS, relKustomizationPath)
	if err != nil {
		return nil, nil, err
	}
	files = links
	for _, dep := range fileDeps {
		files = append(files, dep.Path)
	}
	for _, dep := range dirDeps {
		dirs = append(dirs, dep.Path)
	}
	return files, dirs, nil
}

// ProcessKustomization processes a kustomization file and returns all the
// files and directories it references.
func ProcessKustomization(sourceFS fs.FS, relKustomizationPath string) (files, dirs []Dependency, err error) {
	files, dirs, _, err = process(sourceFS, relKustomizationPath)
	return files, dirs, err
}

func process(sourceFS fs.FS, relKustomizationPath string) (files, dirs []Dependency, links []string, err error) {
	filename := filepath.Base(relKustomizationPath)
	if filename != "kustomization.yaml" {
		return nil, nil, nil, fmt.Errorf("%q was unexpected: %w", relKustomizationPath, ErrUnexpectedFilename)
	}

	dirName := filepath.Dir(relKustomizationPath)

	proc := &processor{
		visitedDirs: make(map[Dependency]struct{}),
	}

	files, dirs, err = proc.processDir(sourceFS, dirName, dirName, nil)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to process kustomize file %q: %w", relKustomizationPath, err)
	}

	return files, dirs, proc.links, nil
}

type processor struct {
	visitedDirs map[Dependency]struct{}
	links       []string
}

// processDir processes the directory at repoPath, which the package has at
// packageBase. parents are the resolved directories being processed above it.
func (p *processor) processDir(sourceFS fs.FS, repoPath, packageBase string, parents []string) (fileDeps, dirDeps []Dependency, err error) {
	// kustomize reads a directory at its symlink-resolved path
	relBase, links, err := resolveSymlinks(sourceFS, repoPath)
	if err != nil {
		// missing, or a link that cannot be resolved here (absolute, or
		// leaving the file system): use the path as it is, and leave it to
		// reading it to fail or not
		log.Debug().Err(err).Msgf("not resolving symlinks in %q", repoPath)
		relBase, links = repoPath, nil
	}
	p.links = append(p.links, links...)

	visited := Dependency{Path: relBase, PackagePath: packageBase}
	if _, ok := p.visitedDirs[visited]; ok {
		log.Warn().Msgf("directory %q already processed", repoPath)
		return nil, nil, nil
	}
	if slices.Contains(parents, relBase) {
		log.Warn().Msgf("directory %q includes itself", repoPath)
		return nil, nil, nil
	}
	parents = append(parents, relBase)

	log.Trace().Caller().Msgf("processing directory %q", relBase)
	p.visitedDirs[visited] = struct{}{}

	absKustPath := filepath.Join(relBase, "kustomization.yaml")

	// Parse using official Kustomization type
	file, err := sourceFS.Open(absKustPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, []Dependency{{Path: relBase, PackagePath: packageBase}}, nil // No kustomization.yaml in this directory, the dir is the important thing
		}

		return nil, nil, fmt.Errorf("failed to open file %q: %w", absKustPath, err)
	}

	content, err := io.ReadAll(file)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read file kustomization.yam: %w", err)
	}

	var kust types.Kustomization
	if err := yaml.Unmarshal(content, &kust); err != nil {
		return nil, nil, fmt.Errorf("failed to parse %q: %w", absKustPath, err)
	}

	// fold deprecated fields (bases, env, helmChartInflationGenerator) into
	// their replacements, as kustomize does
	kust.FixKustomization()

	// collect all the possible files and directories that kustomize can contain
	var filesOrDirectories []string
	filesOrDirectories = append(filesOrDirectories, kust.Resources...)
	// generators, validators and transformers may be inline YAML
	for _, entry := range slices.Concat(kust.Generators, kust.Validators, kust.Transformers) {
		if !strings.Contains(entry, "\n") {
			filesOrDirectories = append(filesOrDirectories, entry)
		}
	}

	var directories []string
	directories = append(directories, kust.Components...)

	files := []string{"kustomization.yaml"}
	files = append(files, kust.Configurations...)
	files = append(files, kust.Crds...)
	if path := kust.OpenAPI["path"]; path != "" {
		files = append(files, path)
	}
	for _, replacement := range kust.Replacements {
		if replacement.Path != "" {
			files = append(files, replacement.Path)
		}
	}

	chartHome := "charts"
	if kust.HelmGlobals != nil && kust.HelmGlobals.ChartHome != "" {
		chartHome = kust.HelmGlobals.ChartHome
	}
	// copied as they are, files or directories, without looking for a
	// kustomization in them
	var plainPaths []string
	for _, helm := range kust.HelmCharts {
		if helm.ValuesFile != "" {
			files = append(files, helm.ValuesFile)
		}
		files = append(files, helm.AdditionalValuesFiles...)
		// a chart kept in the repository rather than pulled; kustomize keeps
		// one pinned to a repo and version under <name>-<version>
		if helm.Name != "" {
			dir := helm.Name
			if helm.Repo != "" && helm.Version != "" {
				dir = helm.Name + "-" + helm.Version
			}
			plainPaths = append(plainPaths, filepath.Join(chartHome, dir))
		}
	}

	generators := make([]types.GeneratorArgs, 0, len(kust.ConfigMapGenerator)+len(kust.SecretGenerator))
	for _, configMap := range kust.ConfigMapGenerator {
		generators = append(generators, configMap.GeneratorArgs)
	}
	for _, secret := range kust.SecretGenerator {
		generators = append(generators, secret.GeneratorArgs)
	}
	for _, generator := range generators {
		files = append(files, generator.EnvSources...)
		for _, source := range generator.FileSources {
			// "[key=]path", where path may be a directory
			if _, path, ok := strings.Cut(source, "="); ok {
				source = path
			}
			plainPaths = append(plainPaths, source)
		}
	}

	for _, patch := range kust.Patches {
		if patch.Path != "" {
			files = append(files, patch.Path)
		}
	}

	for _, patch := range kust.PatchesJson6902 { // nolint:staticcheck // deprecated doesn't mean unused
		if patch.Path != "" {
			files = append(files, patch.Path)
		}
	}

	for _, patch := range kust.PatchesStrategicMerge { // nolint:staticcheck // deprecated doesn't mean unused
		s := string(patch)
		if !strings.Contains(s, "\n") {
			files = append(files, s)
		}
	}

	// clean up the directories and files
	fileDeps = cleanPaths(relBase, packageBase, files)
	dirDeps = cleanPaths(relBase, packageBase, directories)

	// figure out if these are files or directories
	for _, fileOrDirectory := range cleanPaths(relBase, packageBase, filesOrDirectories) {
		file, err := sourceFS.Open(fileOrDirectory.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to stat %s: %w", fileOrDirectory.Path, err)
		}

		stat, err := file.Stat()
		_ = file.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to stat %s: %w", fileOrDirectory.Path, err)
		} else if stat.IsDir() {
			dirDeps = append(dirDeps, fileOrDirectory)
		} else {
			fileDeps = append(fileDeps, fileOrDirectory)
		}
	}

	var plainDirs []Dependency
	for _, path := range cleanPaths(relBase, packageBase, plainPaths) {
		stat, err := fs.Stat(sourceFS, path.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// a chart that is pulled, or a file kustomize will report missing
		case err != nil:
			return nil, nil, fmt.Errorf("failed to stat %s: %w", path.Path, err)
		case stat.IsDir():
			plainDirs = append(plainDirs, path)
		default:
			fileDeps = append(fileDeps, path)
		}
	}

	allFiles := fileDeps
	allDirs := plainDirs

	// process directories and add them
	for _, dir := range dirDeps {
		subFiles, subDirs, err := p.processDir(sourceFS, dir.Path, dir.PackagePath, parents)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to process %q: %w", dir.Path, err)
		}
		allFiles = append(allFiles, subFiles...)
		allDirs = append(allDirs, subDirs...)
	}

	return allFiles, allDirs, nil
}

// cleanPaths resolves the paths in a kustomization in the repository
// directory relativeBase, which the package has at packageBase.
func cleanPaths(relativeBase, packageBase string, paths []string) []Dependency {
	var result []Dependency

	for _, path := range paths {
		if isRemoteResource(path) {
			continue
		}

		if after, ok := strings.CutPrefix(path, "/"); ok {
			result = append(result, Dependency{Path: after, PackagePath: after})
		} else {
			result = append(result, Dependency{
				Path:        filepath.Join(relativeBase, path),
				PackagePath: filepath.Join(packageBase, path),
			})
		}
	}

	return result
}

// maxSymlinks bounds how many links resolveSymlinks follows.
const maxSymlinks = 255

// resolveSymlinks returns name with every symlink in it replaced by its
// target, as filepath.EvalSymlinks does but within fsys, and the links it
// followed. kustomize does this to a directory before reading it. A file
// system that cannot read links is taken to have none.
func resolveSymlinks(fsys fs.FS, name string) (resolved string, links []string, err error) {
	linkFS, ok := fsys.(fs.ReadLinkFS)
	if !ok {
		return name, nil, nil
	}
	resolved = "."
	rest := strings.Split(filepath.ToSlash(filepath.Clean(name)), "/")
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			// the parent of what has been resolved so far, links included
			if resolved == "." {
				return "", nil, fmt.Errorf("%s: %w", name, fs.ErrInvalid)
			}
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		info, err := linkFS.Lstat(filepath.ToSlash(next))
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			resolved = next
			continue
		}
		if len(links) == maxSymlinks {
			return "", nil, fmt.Errorf("%s: too many links", name)
		}
		links = append(links, next)
		target, err := linkFS.ReadLink(filepath.ToSlash(next))
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			return "", nil, fmt.Errorf("%s: link to absolute path %q", next, target)
		}
		// the target is relative to the link's directory, which is resolved;
		// its parts are walked as they are, since "x/.." is the parent of
		// where x points if x is a link
		rest = append(strings.Split(filepath.ToSlash(target), "/"), rest...)
	}
	return resolved, links, nil
}

func isRemoteResource(resource string) bool {
	// Check for URL schemes
	if strings.Contains(resource, "://") {
		return true
	}

	// Check for common Git SSH patterns
	if strings.HasPrefix(resource, "git@") {
		return true
	}

	// Check for Kustomize's special GitHub/Bitbucket shorthand
	if strings.HasPrefix(resource, "github.com/") ||
		strings.HasPrefix(resource, "bitbucket.org/") ||
		strings.HasPrefix(resource, "gitlab.com/") {
		return true
	}

	// Check for HTTP(S) URLs without explicit scheme (kustomize allows this)
	if strings.HasPrefix(resource, "//") {
		return true
	}

	return false
}
