package appdir

import (
	"fmt"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const concurrencyRepo = "https://github.com/example/apps.git"

func newTestApp(name, path string, valueFiles ...string) *v1alpha1.Application {
	src := &v1alpha1.ApplicationSource{RepoURL: concurrencyRepo, Path: path}
	if len(valueFiles) > 0 {
		src.Helm = &v1alpha1.ApplicationSourceHelm{ValueFiles: valueFiles}
	}
	return &v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd"},
		Spec:       v1alpha1.ApplicationSpec{Source: src},
	}
}

func newTestAppSet(name, path string) *v1alpha1.ApplicationSet {
	return &v1alpha1.ApplicationSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "argocd"},
		Spec: v1alpha1.ApplicationSetSpec{
			Template: v1alpha1.ApplicationSetTemplate{
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{RepoURL: concurrencyRepo, Path: path},
				},
			},
		},
	}
}

// TestVcsToArgoMap_ConcurrentWatchersAndChecks runs informer-style writers
// alongside the reads a check makes when it builds its matcher. Run with
// -race: before VcsToArgoMap was locked this reported data races, and could
// crash with "concurrent map read and map write".
func TestVcsToArgoMap_ConcurrentWatchersAndChecks(t *testing.T) {
	v2a := NewVcsToArgoMap("vcs-username")
	rootFS := fstest.MapFS{
		"apps/app-0/kustomization.yaml": {Data: []byte("resources:\n- ../base\n")},
	}

	const writers, readers, iterations = 4, 4, 200
	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range iterations {
				name := fmt.Sprintf("app-%d-%d", w, i%10)
				path := fmt.Sprintf("apps/app-%d", i%10)
				app := newTestApp(name, path, "values.yaml")
				v2a.AddApp(app)
				v2a.UpdateApp(app, newTestApp(name, path+"-moved", "values.yaml"))
				v2a.DeleteApp(newTestApp(name, path+"-moved", "values.yaml"))

				appSet := newTestAppSet(name, path)
				v2a.AddAppSet(appSet)
				v2a.UpdateAppSet(appSet, newTestAppSet(name, path+"-moved"))
				v2a.DeleteAppSet(newTestAppSet(name, path+"-moved"))
			}
		})
	}

	for range readers {
		wg.Go(func() {
			for range iterations {
				// What affected_apps.NewArgocdMatcher does for every check.
				apps := NewAppDirectory().
					Union(v2a.GetAppsInRepo(concurrencyRepo)).
					Union(v2a.WalkKustomizeApps(concurrencyRepo, rootFS))
				_ = apps.FindAppsBasedOnChangeList([]string{"apps/app-1/values.yaml"}, "main")
				_ = NewAppSetDirectory().Union(v2a.GetAppSetsInRepo(concurrencyRepo)).Count()
				_ = v2a.GetVcsRepos()
				_ = v2a.RepoCount()
			}
		})
	}

	wg.Wait()
}

// TestVcsToArgoMap_GetAppsInRepoReturnsSnapshot checks that callers get a copy:
// changing it, or the map afterwards, does not affect the other.
func TestVcsToArgoMap_GetAppsInRepoReturnsSnapshot(t *testing.T) {
	v2a := NewVcsToArgoMap("vcs-username")
	v2a.AddApp(newTestApp("app-1", "apps/app-1", "values.yaml"))

	snapshot := v2a.GetAppsInRepo(concurrencyRepo)
	require.Equal(t, 1, snapshot.AppsCount())

	// Changes to the map are not visible in an earlier snapshot.
	v2a.AddApp(newTestApp("app-2", "apps/app-2"))
	assert.Equal(t, 1, snapshot.AppsCount())
	assert.Equal(t, 2, v2a.GetAppsInRepo(concurrencyRepo).AppsCount())

	// Changes to a snapshot, including the Applications in it, are not
	// visible in the map.
	snapshot.AddApp(*newTestApp("app-3", "apps/app-3"))
	apps := snapshot.GetApps(func(app v1alpha1.Application) bool { return app.Name == "app-1" })
	require.Len(t, apps, 1)
	apps[0].Spec.Source.Helm.ValueFiles[0] = "mutated.yaml"

	fresh := v2a.GetAppsInRepo(concurrencyRepo)
	assert.Equal(t, 2, fresh.AppsCount())
	assert.Equal(t, []string{"values.yaml"}, fresh.appsMap["app-1"].Spec.Source.Helm.ValueFiles)
}

// TestVcsToArgoMap_GetInRepoDoesNotInsert checks that looking up an unknown
// repository doesn't add an entry, so reads never write to the map.
func TestVcsToArgoMap_GetInRepoDoesNotInsert(t *testing.T) {
	v2a := NewVcsToArgoMap("vcs-username")

	assert.Equal(t, 0, v2a.GetAppsInRepo("https://github.com/example/unknown.git").AppsCount())
	assert.Equal(t, 0, v2a.GetAppSetsInRepo("https://github.com/example/unknown.git").Count())
	assert.Equal(t, 0, v2a.RepoCount())
	assert.Equal(t, 0, v2a.AppSetRepoCount())
	assert.Empty(t, v2a.GetVcsRepos())
}

// TestUnion_DoesNotShareBackingArrays checks that Union copies the name
// lists, so appending to the result can't write into either input.
func TestUnion_DoesNotShareBackingArrays(t *testing.T) {
	a := NewAppDirectory()
	a.appDirs["apps/shared"] = make([]string, 1, 4)
	a.appDirs["apps/shared"][0] = "app-a"
	b := NewAppDirectory()
	b.appDirs["apps/shared"] = []string{"app-b"}

	joined := a.Union(b)
	joined.addDir("app-c", "apps/shared")

	assert.Equal(t, []string{"app-a"}, a.appDirs["apps/shared"])
	// Look past a's length into its spare capacity: Union must not have
	// written there.
	assert.Equal(t, "", a.appDirs["apps/shared"][:2][1])
	assert.Equal(t, []string{"app-a", "app-b", "app-c"}, joined.appDirs["apps/shared"])
}

// A zero VcsToArgoMap (as in container.Container{}) has no lock; reads on it
// must return nothing rather than panic.
func TestVcsToArgoMap_ZeroValueReads(t *testing.T) {
	var v2a VcsToArgoMap
	assert.Equal(t, 0, v2a.GetAppsInRepo(concurrencyRepo).AppsCount())
	assert.Equal(t, 0, v2a.GetAppSetsInRepo(concurrencyRepo).Count())
	assert.Equal(t, 0, v2a.WalkKustomizeApps(concurrencyRepo, fstest.MapFS{}).AppsCount())
	assert.Empty(t, v2a.GetVcsRepos())
	assert.Equal(t, 0, v2a.RepoCount())
}

// Snapshots leave out status, which checks don't read and which is most of
// each object.
func TestVcsToArgoMap_SnapshotsOmitStatus(t *testing.T) {
	v2a := NewVcsToArgoMap("vcs-username")
	app := newTestApp("app-1", "apps/app-1")
	app.Status.Resources = []v1alpha1.ResourceStatus{{Name: "cm"}}
	v2a.AddApp(app)
	appSet := newTestAppSet("set-1", "apps/set-1")
	appSet.Status.Resources = []v1alpha1.ResourceStatus{{Name: "app"}}
	v2a.AddAppSet(appSet)

	assert.Empty(t, v2a.GetAppsInRepo(concurrencyRepo).appsMap["app-1"].Status.Resources)
	assert.Empty(t, v2a.GetAppSetsInRepo(concurrencyRepo).appSetsMap["set-1"].Status.Resources)
}
