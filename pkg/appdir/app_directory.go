package appdir

import (
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog/log"
)

// AppDirectory manages the mapping between applications and their associated directories and files.
// It provides functionality to track which applications are affected by changes in specific directories or files,
// and maintains a collection of Argo CD applications.
type AppDirectory struct {
	// appDirs maps directory paths to the names of applications that use those directories.
	// This is used to quickly identify which applications are affected when changes occur in a directory.
	appDirs map[string][]string

	// appFiles maps file paths to the names of applications that use those files.
	// This is used to quickly identify which applications are affected when specific files change.
	appFiles map[string][]string

	// appsMap stores the full Argo CD application definitions, indexed by application name.
	// This serves as the source of truth for application configurations.
	appsMap map[string]v1alpha1.Application
}

func NewAppDirectory() *AppDirectory {
	return &AppDirectory{
		appDirs:  make(map[string][]string),
		appFiles: make(map[string][]string),
		appsMap:  make(map[string]v1alpha1.Application),
	}
}

func (d *AppDirectory) AppsCount() int {
	return len(d.appsMap)
}

func (d *AppDirectory) AppFilesCount() int {
	return len(d.appFiles)
}

func (d *AppDirectory) AppDirsCount() int {
	return len(d.appDirs)
}

func (d *AppDirectory) Union(other *AppDirectory) *AppDirectory {
	var join AppDirectory
	join.appsMap = mergeMaps(d.appsMap, other.appsMap, takeFirst[v1alpha1.Application])
	join.appDirs = mergeMaps(d.appDirs, other.appDirs, mergeLists[string])
	join.appFiles = mergeMaps(d.appFiles, other.appFiles, mergeLists[string])
	return &join
}

// FindAppsBasedOnChangeList receives a list of modified file paths and
// returns the list of applications that are affected by the changes.
//
// changeList: a slice of strings representing the paths of modified files.
// targetBranch: the branch name to compare against the target revision of the applications.
// defaultBranch: the repository's default branch, which sources at HEAD follow; may be empty.
// e.g. changeList = ["path/to/file1", "path/to/file2"]
func (d *AppDirectory) FindAppsBasedOnChangeList(changeList []string, targetBranch, defaultBranch string) []v1alpha1.Application {
	log.Debug().Caller().Msgf("checking %d changes", len(changeList))

	appsSet := make(map[string]struct{})
	for _, changePath := range changeList {
		log.Debug().Caller().Msgf("change: %s", changePath)
		for dir, appNames := range d.appDirs {
			if dirContainsPath(dir, changePath) {
				log.Debug().Caller().
					Str("changePath", changePath).
					Str("dir", dir).
					Msg("dir match!")
				for _, appName := range appNames {
					appsSet[appName] = struct{}{}
				}
			}
		}

		appNames, ok := d.appFiles[changePath]
		if ok {
			log.Debug().Caller().Str("changePath", changePath).Msg("file match!")
			for _, appName := range appNames {
				appsSet[appName] = struct{}{}
			}
		}
	}

	var appsSlice []v1alpha1.Application
	for appName := range appsSet {
		app, ok := d.appsMap[appName]
		if !ok {
			log.Warn().Msgf("failed to find matched app named '%s'", appName)
			continue
		}

		if !shouldInclude(app, targetBranch, defaultBranch) {
			log.Debug().Caller().
				Msgf("target revision of %s is %s and does not match '%s'", appName, getTargetRevision(app), targetBranch)
			continue
		}

		appsSlice = append(appsSlice, app)
	}

	log.Debug().Caller().Msgf("matched %d files into %d apps", len(changeList), len(appsSet))
	return appsSlice
}

// dirContainsPath reports whether changePath (a repo-relative file path, e.g.
// "charts/foo/values.yaml") falls within dir (an ArgoCD application source
// path, e.g. "charts/foo", "/charts/foo", ".", "/", or "").
//
// ArgoCD treats an empty path, ".", and "/" as all meaning "the repository
// root", so an app configured with any of those source paths is affected by
// every change in the repo. Beyond that, matching is done on path segment
// boundaries (rather than a raw string prefix) so that, for example, dir
// "apps" does not incorrectly match changePath "apps-other/foo.yaml".
func dirContainsPath(dir, changePath string) bool {
	changePath = path.Clean(changePath)

	dir = path.Clean(dir)
	if dir == "." || dir == "/" {
		// path.Clean("") == "."
		return true
	}
	dir = strings.TrimPrefix(dir, "/")

	if changePath == dir {
		return true
	}

	return strings.HasPrefix(changePath, dir+"/")
}

func getTargetRevision(app v1alpha1.Application) string {
	return app.Spec.GetSource().TargetRevision
}

// shouldInclude reports whether a pull request into targetBranch can affect
// app. A source at HEAD follows the repository's default branch; when that is
// not known, main and master are taken as default.
func shouldInclude(app v1alpha1.Application, targetBranch, defaultBranch string) bool {
	// Consider every source: a multi-source Application whose values live in a
	// git source (targetRevision=<branch>) must be included even when the first
	// source is a versioned Helm chart (targetRevision=<chart version>).
	// getTargetRevision(app) only reads app.Spec.GetSource() == Sources[0], so
	// "chart-first" multi-source apps were incorrectly excluded from PR checks.
	for _, source := range getSources(app) {
		targetRevision := source.TargetRevision
		if targetRevision == "" {
			return true
		}
		if targetRevision == targetBranch {
			return true
		}
		if targetRevision == "HEAD" && isDefaultBranch(targetBranch, defaultBranch) {
			return true
		}
	}

	return false
}

func isDefaultBranch(branch, defaultBranch string) bool {
	if defaultBranch != "" {
		return branch == defaultBranch
	}
	return branch == "main" || branch == "master"
}

func (d *AppDirectory) GetApps(filter func(stub v1alpha1.Application) bool) []v1alpha1.Application {
	return filterValues(d.appsMap, filter)
}

// filterValues returns the values of m that filter keeps, or all of them if
// filter is nil, in map order.
func filterValues[T any](m map[string]T, filter func(T) bool) []T {
	var result []T
	for _, value := range m {
		if filter != nil && !filter(value) {
			continue
		}
		result = append(result, value)
	}
	return result
}

func (d *AppDirectory) AddApp(app v1alpha1.Application) {
	if _, exists := d.appsMap[app.Name]; exists {
		log.Debug().Caller().Msgf("app %s already exists", app.Name)
		return
	}

	for _, src := range getSources(app) {
		sourcePath := src.Path
		log.Debug().
			Caller().
			Str("appName", app.Name).
			Str("cluster-name", app.Spec.Destination.Name).
			Str("cluster-server", app.Spec.Destination.Server).
			Str("source", sourcePath).
			Msg("add app")

		d.appsMap[app.Name] = app
		d.addDir(app.Name, sourcePath)

		for _, path := range helmFilePaths(src) {
			d.addFile(app.Name, path)
		}
	}
}

func getSources(app v1alpha1.Application) []v1alpha1.ApplicationSource {
	if !app.Spec.HasMultipleSources() {
		return []v1alpha1.ApplicationSource{*app.Spec.Source}
	}

	return app.Spec.Sources
}

func (d *AppDirectory) addDir(appName, path string) {
	d.appDirs[path] = append(d.appDirs[path], appName)
}

func (d *AppDirectory) addFile(appName, path string) {
	d.appFiles[path] = append(d.appFiles[path], appName)
}

func (d *AppDirectory) RemoveApp(app v1alpha1.Application) {
	log.Debug().
		Caller().
		Str("appName", app.Name).
		Str("cluster-name", app.Spec.Destination.Name).
		Str("cluster-server", app.Spec.Destination.Server).
		Msg("delete app")

	// remove app from appsMap
	delete(d.appsMap, app.Name)

	// Clean up every source's dirs and files, as AddApp added them
	for _, src := range getSources(app) {
		d.appDirs[src.Path] = removeFirst(d.appDirs[src.Path], app.Name)
		for _, path := range helmFilePaths(src) {
			d.appFiles[path] = removeFirst(d.appFiles[path], app.Name)
		}
	}
}

func mergeMaps[T any](first map[string]T, second map[string]T, combine func(T, T) T) map[string]T {
	result := make(map[string]T)
	maps.Copy(result, first)
	for key, value := range second {
		exist, ok := result[key]
		if ok {
			result[key] = combine(exist, value)
		} else {
			result[key] = value
		}
	}
	return result
}

// mergeLists returns a new slice, so the result never shares a backing array
// with a or b.
func mergeLists[T any](a []T, b []T) []T {
	result := make([]T, 0, len(a)+len(b))
	result = append(result, a...)
	return append(result, b...)
}

func cloneLists(m map[string][]string) map[string][]string {
	result := make(map[string][]string, len(m))
	for key, value := range m {
		result[key] = slices.Clone(value)
	}
	return result
}

// clone returns a deep copy, including the Applications, so callers can read
// and modify it without affecting d. The Applications' status is left out:
// checks don't read it, and it is most of each object.
func (d *AppDirectory) clone() *AppDirectory {
	apps := make(map[string]v1alpha1.Application, len(d.appsMap))
	for name, app := range d.appsMap {
		app.Status = v1alpha1.ApplicationStatus{}
		apps[name] = *app.DeepCopy()
	}
	return &AppDirectory{
		appDirs:  cloneLists(d.appDirs),
		appFiles: cloneLists(d.appFiles),
		appsMap:  apps,
	}
}

func takeFirst[T any](a, _ T) T {
	return a
}

// removeFirst removes the first element equal to v.
func removeFirst[T comparable](s []T, v T) []T {
	if i := slices.Index(s, v); i >= 0 {
		return slices.Delete(s, i, i+1)
	}
	return s
}

// helmFilePaths are the Helm file parameters and value files of src, as
// repo paths.
func helmFilePaths(src v1alpha1.ApplicationSource) []string {
	if src.Helm == nil {
		return nil
	}
	paths := make([]string, 0, len(src.Helm.FileParameters)+len(src.Helm.ValueFiles))
	for _, param := range src.Helm.FileParameters {
		paths = append(paths, filepath.Join(src.Path, param.Path))
	}
	for _, valueFile := range src.Helm.ValueFiles {
		paths = append(paths, filepath.Join(src.Path, valueFile))
	}
	return paths
}
