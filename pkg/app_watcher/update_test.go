package app_watcher

import (
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/appdir"
)

const updateRepo = "https://git.example.com/org/repo.git"

func cachedApp(t *testing.T, m appdir.VcsToArgoMap) v1alpha1.Application {
	t.Helper()
	apps := m.GetAppsInRepo(updateRepo).GetApps(nil)
	require.Len(t, apps, 1)
	return apps[0]
}

// Changes to any part of the spec, or to labels and annotations, reach the
// cached Application; status changes alone do not trigger an update.
func TestApplicationUpdatedRefreshesWholeApp(t *testing.T) {
	base := func() *v1alpha1.Application {
		return &v1alpha1.Application{
			Name: "app", Namespace: "argocd",
			Spec: v1alpha1.ApplicationSpec{
				Source:      &v1alpha1.ApplicationSource{RepoURL: updateRepo, Path: "app"},
				Destination: v1alpha1.ApplicationDestination{Server: "https://old", Namespace: "a"},
				Project:     "default",
			},
		}
	}
	changes := map[string]func(*v1alpha1.Application){
		"destination": func(a *v1alpha1.Application) { a.Spec.Destination.Server = "https://new" },
		"project":     func(a *v1alpha1.Application) { a.Spec.Project = "other" },
		"syncPolicy": func(a *v1alpha1.Application) {
			a.Spec.SyncPolicy = &v1alpha1.SyncPolicy{Automated: &v1alpha1.SyncPolicyAutomated{}}
		},
		"ignoreDifferences": func(a *v1alpha1.Application) {
			a.Spec.IgnoreDifferences = v1alpha1.IgnoreDifferences{{Kind: "Deployment"}}
		},
		"annotations": func(a *v1alpha1.Application) { a.Annotations = map[string]string{"x": "y"} },
		"labels":      func(a *v1alpha1.Application) { a.Labels = map[string]string{"x": "y"} },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			ctrl := &ApplicationWatcher{vcsToArgoMap: appdir.NewVcsToArgoMap("u")}
			old := base()
			ctrl.vcsToArgoMap.AddApp(old)
			updated := base()
			change(updated)
			ctrl.onApplicationUpdated(old, updated)
			assert.Equal(t, *updated, cachedApp(t, ctrl.vcsToArgoMap))
		})
	}

	t.Run("status only", func(t *testing.T) {
		ctrl := &ApplicationWatcher{vcsToArgoMap: appdir.NewVcsToArgoMap("u")}
		old := base()
		ctrl.vcsToArgoMap.AddApp(old)
		updated := base()
		updated.Status.Sync.Status = v1alpha1.SyncStatusCodeSynced
		updated.ResourceVersion = "2"
		ctrl.onApplicationUpdated(old, updated)
		assert.Equal(t, *old, cachedApp(t, ctrl.vcsToArgoMap))
	})
}

// Same for ApplicationSets.
func TestApplicationSetUpdatedRefreshesWholeSpec(t *testing.T) {
	base := func() *v1alpha1.ApplicationSet {
		return &v1alpha1.ApplicationSet{
			Name: "set", Namespace: "argocd",
			Spec: v1alpha1.ApplicationSetSpec{
				Template: v1alpha1.ApplicationSetTemplate{Spec: v1alpha1.ApplicationSpec{
					Source:      &v1alpha1.ApplicationSource{RepoURL: updateRepo, Path: "apps"},
					Destination: v1alpha1.ApplicationDestination{Server: "https://old"},
				}},
			},
		}
	}
	ctrl := &ApplicationSetWatcher{vcsToArgoMap: appdir.NewVcsToArgoMap("u")}
	old := base()
	ctrl.vcsToArgoMap.AddAppSet(old)
	updated := base()
	updated.Spec.Template.Spec.Destination.Server = "https://new"
	updated.Annotations = map[string]string{"x": "y"}
	ctrl.onApplicationSetUpdated(old, updated)

	sets := ctrl.vcsToArgoMap.GetAppSetsInRepo(updateRepo).GetAppSets(nil)
	require.Len(t, sets, 1)
	assert.Equal(t, *updated, sets[0])
}
