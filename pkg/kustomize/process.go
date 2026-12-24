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

// ProcessKustomizationFile processes a kustomization file and returns all the files and directories it references.
func ProcessKustomizationFile(sourceFS fs.FS, relKustomizationPath string) (files, dirs []string, err error) {
	filename := filepath.Base(relKustomizationPath)
	if filename != "kustomization.yaml" {
		return nil, nil, fmt.Errorf("%q was unexpected: %w", relKustomizationPath, ErrUnexpectedFilename)
	}

	dirName := filepath.Dir(relKustomizationPath)

	proc := processor{
		visitedDirs: make(map[string]struct{}),
	}

	files, dirs, err = proc.processDir(sourceFS, dirName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to process kustomize file %q: %w", relKustomizationPath, err)
	}

	return files, dirs, nil
}

type processor struct {
	visitedDirs map[string]struct{}
}

func (p processor) processDir(sourceFS fs.FS, relBase string) (files, dirs []string, err error) {
	if _, ok := p.visitedDirs[relBase]; ok {
		log.Warn().Msgf("directory %q already processed", relBase)
		return nil, nil, nil
	}

	log.Trace().Caller().Msgf("processing directory %q", relBase)
	p.visitedDirs[relBase] = struct{}{}

	absKustPath := filepath.Join(relBase, "kustomization.yaml")

	// Parse using official Kustomization type
	file, err := sourceFS.Open(absKustPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, []string{relBase}, nil // No kustomization.yaml in this directory, the dir is the important thing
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

	files = []string{"kustomization.yaml"}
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
	filesOrDirectories = cleanPaths(relBase, filesOrDirectories)
	directories = cleanPaths(relBase, directories)
	files = cleanPaths(relBase, files)
	plainPaths = cleanPaths(relBase, plainPaths)

	// figure out if these are files or directories
	for _, fileOrDirectory := range filesOrDirectories {
		file, err := sourceFS.Open(fileOrDirectory)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to stat %s: %w", fileOrDirectory, err)
		}

		stat, err := file.Stat()
		_ = file.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to stat %s: %w", fileOrDirectory, err)
		} else if stat.IsDir() {
			directories = append(directories, fileOrDirectory)
		} else {
			files = append(files, fileOrDirectory)
		}
	}

	var plainDirs []string
	for _, path := range plainPaths {
		stat, err := fs.Stat(sourceFS, path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// a chart that is pulled, or a file kustomize will report missing
		case err != nil:
			return nil, nil, fmt.Errorf("failed to stat %s: %w", path, err)
		case stat.IsDir():
			plainDirs = append(plainDirs, path)
		default:
			files = append(files, path)
		}
	}

	allFiles := append([]string(nil), files...)
	allDirs := plainDirs

	// process directories and add them
	for _, relResource := range directories {
		subFiles, subDirs, err := p.processDir(sourceFS, relResource)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to process %q: %w", relResource, err)
		}
		allFiles = append(allFiles, subFiles...)
		allDirs = append(allDirs, subDirs...)
	}

	return allFiles, allDirs, nil
}

func cleanPaths(relativeBase string, paths []string) []string {
	var result []string

	for _, path := range paths {
		if isRemoteResource(path) {
			continue
		}

		if after, ok := strings.CutPrefix(path, "/"); ok {
			path = after
		} else {
			path = filepath.Join(relativeBase, path)
		}
		result = append(result, path)
	}

	return result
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
