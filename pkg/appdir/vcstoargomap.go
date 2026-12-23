package appdir

import (
	"io/fs"
	"path/filepath"
	"sync"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog/log"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/kustomize"
)

// VcsToArgoMap maps repositories to the Argo CD Applications and
// ApplicationSets that use them. The app watchers update it from informer
// callbacks while checks read it, so every access goes through mu, which is
// shared by all copies of the value. Readers get deep copies, so they can keep
// using what they got after the lock is released.
type VcsToArgoMap struct {
	username        string
	mu              *sync.RWMutex
	appDirByRepo    map[pkg.RepoURL]*AppDirectory
	appSetDirByRepo map[pkg.RepoURL]*AppSetDirectory
}

func NewVcsToArgoMap(vcsUsername string) VcsToArgoMap {
	return VcsToArgoMap{
		username:        vcsUsername,
		mu:              &sync.RWMutex{},
		appDirByRepo:    make(map[pkg.RepoURL]*AppDirectory),
		appSetDirByRepo: make(map[pkg.RepoURL]*AppSetDirectory),
	}
}

// rlock takes the read lock and returns the unlock. A zero VcsToArgoMap has
// no lock and no entries, and reads on it return nothing, as before locking.
func (v2a VcsToArgoMap) rlock() (unlock func()) {
	if v2a.mu == nil {
		return func() {}
	}
	v2a.mu.RLock()
	return v2a.mu.RUnlock
}

func (v2a VcsToArgoMap) lock() (unlock func()) {
	if v2a.mu == nil {
		return func() {}
	}
	v2a.mu.Lock()
	return v2a.mu.Unlock
}

// RepoCount returns the number of repositories with Applications.
func (v2a VcsToArgoMap) RepoCount() int {
	defer v2a.rlock()()
	return len(v2a.appDirByRepo)
}

// AppSetRepoCount returns the number of repositories with ApplicationSets.
func (v2a VcsToArgoMap) AppSetRepoCount() int {
	defer v2a.rlock()()
	return len(v2a.appSetDirByRepo)
}

func normalizeRepoURL(repoCloneUrl string) pkg.RepoURL {
	repoUrl, _, err := pkg.NormalizeRepoUrl(repoCloneUrl)
	if err != nil {
		log.Warn().Err(err).Msgf("failed to parse %s", repoCloneUrl)
	}
	return repoUrl
}

// GetAppsInRepo returns a copy of the AppDirectory for the repository, or an
// empty one if no Application uses it.
func (v2a VcsToArgoMap) GetAppsInRepo(repoCloneUrl string) *AppDirectory {
	repoUrl := normalizeRepoURL(repoCloneUrl)

	defer v2a.rlock()()
	if appdir := v2a.appDirByRepo[repoUrl]; appdir != nil {
		return appdir.clone()
	}
	return NewAppDirectory()
}

// GetAppSetsInRepo returns a copy of the AppSetDirectory for the repository,
// or an empty one if no ApplicationSet uses it.
func (v2a VcsToArgoMap) GetAppSetsInRepo(repoCloneUrl string) *AppSetDirectory {
	repoUrl := normalizeRepoURL(repoCloneUrl)

	defer v2a.rlock()()
	if appSetDir := v2a.appSetDirByRepo[repoUrl]; appSetDir != nil {
		return appSetDir.clone()
	}
	return NewAppSetDirectory()
}

// appsInRepoLocked returns the live AppDirectory for the repository, creating
// it if needed. The caller must hold the write lock.
func (v2a VcsToArgoMap) appsInRepoLocked(repoCloneUrl string) *AppDirectory {
	repoUrl := normalizeRepoURL(repoCloneUrl)
	appdir := v2a.appDirByRepo[repoUrl]
	if appdir == nil {
		appdir = NewAppDirectory()
		v2a.appDirByRepo[repoUrl] = appdir
	}
	return appdir
}

// appSetsInRepoLocked returns the live AppSetDirectory for the repository,
// creating it if needed. The caller must hold the write lock.
func (v2a VcsToArgoMap) appSetsInRepoLocked(repoCloneUrl string) *AppSetDirectory {
	repoUrl := normalizeRepoURL(repoCloneUrl)
	appSetDir := v2a.appSetDirByRepo[repoUrl]
	if appSetDir == nil {
		appSetDir = NewAppSetDirectory()
		v2a.appSetDirByRepo[repoUrl] = appSetDir
	}
	return appSetDir
}

type appSourcePath struct{ name, path string }

// appSourcePaths returns the name and source path of each Application using
// the repository, without copying the Applications.
func (v2a VcsToArgoMap) appSourcePaths(cloneURL string) []appSourcePath {
	repoUrl := normalizeRepoURL(cloneURL)

	defer v2a.rlock()()
	appdir := v2a.appDirByRepo[repoUrl]
	if appdir == nil {
		return nil
	}
	paths := make([]appSourcePath, 0, len(appdir.appsMap))
	for name, app := range appdir.appsMap {
		paths = append(paths, appSourcePath{name: name, path: app.Spec.GetSource().Path})
	}
	return paths
}

func (v2a VcsToArgoMap) WalkKustomizeApps(cloneURL string, rootFS fs.FS) *AppDirectory {
	result := NewAppDirectory()
	for _, app := range v2a.appSourcePaths(cloneURL) {
		appPath := app.path

		kustomizePath := filepath.Join(appPath, "kustomization.yaml")
		kustomizeFiles, kustomizeDir, err := kustomize.ProcessKustomizationFile(rootFS, kustomizePath)
		if err != nil {
			log.Error().Err(err).Msgf("failed to parse kustomize.yaml in %s", appPath)
		}
		for _, file := range kustomizeFiles {
			result.addFile(app.name, file)
		}
		for _, dir := range kustomizeDir {
			result.addDir(app.name, dir)
		}
	}

	return result
}

func (v2a VcsToArgoMap) processApp(app v1alpha1.Application, fn func(*AppDirectory)) {

	if src := app.Spec.Source; src != nil {
		fn(v2a.appsInRepoLocked(src.RepoURL))
	}

	for _, src := range app.Spec.Sources {
		fn(v2a.appsInRepoLocked(src.RepoURL))
	}
}

func (v2a VcsToArgoMap) AddApp(app *v1alpha1.Application) {
	defer v2a.lock()()
	v2a.processApp(*app, func(directory *AppDirectory) {
		directory.AddApp(*app)
	})
}

func (v2a VcsToArgoMap) UpdateApp(old *v1alpha1.Application, new *v1alpha1.Application) {
	defer v2a.lock()()
	v2a.processApp(*old, func(directory *AppDirectory) {
		directory.RemoveApp(*old)
	})

	v2a.processApp(*new, func(directory *AppDirectory) {
		directory.AddApp(*new)
	})
}

func (v2a VcsToArgoMap) DeleteApp(app *v1alpha1.Application) {
	defer v2a.lock()()
	v2a.processApp(*app, func(directory *AppDirectory) {
		directory.RemoveApp(*app)
	})
}

func (v2a VcsToArgoMap) GetVcsRepos() []string {
	defer v2a.rlock()()

	var repos []string

	for key := range v2a.appDirByRepo {
		repos = append(repos, key.CloneURL(v2a.username))
	}
	for key := range v2a.appSetDirByRepo {
		repos = append(repos, key.CloneURL(v2a.username))
	}
	return repos
}

func (v2a VcsToArgoMap) AddAppSet(app *v1alpha1.ApplicationSet) {
	defer v2a.lock()()

	if app.Spec.Template.Spec.GetSource().RepoURL == "" {
		log.Warn().Msgf("%s/%s: no source, skipping", app.Namespace, app.Name)
		return
	}

	appSetDirectory := v2a.appSetsInRepoLocked(app.Spec.Template.Spec.GetSource().RepoURL)
	appSetDirectory.ProcessAppSet(*app)
}

func (v2a VcsToArgoMap) UpdateAppSet(old *v1alpha1.ApplicationSet, new *v1alpha1.ApplicationSet) {
	defer v2a.lock()()

	if new.Spec.Template.Spec.GetSource().RepoURL == "" {
		log.Warn().Msgf("%s/%s: no source, skipping", new.Namespace, new.Name)
		return
	}

	oldAppDirectory := v2a.appSetsInRepoLocked(old.Spec.Template.Spec.GetSource().RepoURL)
	oldAppDirectory.RemoveAppSet(*old)

	appSetDirectory := v2a.appSetsInRepoLocked(new.Spec.Template.Spec.GetSource().RepoURL)
	appSetDirectory.ProcessAppSet(*new)
}

func (v2a VcsToArgoMap) DeleteAppSet(app *v1alpha1.ApplicationSet) {
	defer v2a.lock()()

	if app.Spec.Template.Spec.GetSource().RepoURL == "" {
		log.Warn().Msgf("%s/%s: no source, skipping", app.Namespace, app.Name)
		return
	}

	appSetDirectory := v2a.appSetsInRepoLocked(app.Spec.Template.Spec.GetSource().RepoURL)
	appSetDirectory.RemoveAppSet(*app)
}
