package appdir

import (
	"sync"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
)

// TestAddApp tests the AddAppSet method from the VcsToArgoMap type.
func TestAddApp(t *testing.T) {
	// Setup your mocks and expected calls here.

	v2a := NewVcsToArgoMap("vcs-username") // This would be mocked accordingly.
	app1 := &v1alpha1.Application{
		Name: "test-app-1", Namespace: "default",
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argo-cd.git",
				Path:    "test-app-1",
			},
		},
	}

	v2a.AddApp(app1)
	appDir := v2a.GetAppsInRepo("https://github.com/argoproj/argo-cd.git")

	assert.Equal(t, 1, appDir.AppsCount())
	assert.Len(t, appDir.appDirs["test-app-1"], 1)

	// Assertions to verify the behavior here.
	app2 := &v1alpha1.Application{
		Name: "test-app-2", Namespace: "default",
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argo-cd.git",
				Path:    "test-app-2",
			},
		},
	}

	v2a.AddApp(app2)
	appDir = v2a.GetAppsInRepo("https://github.com/argoproj/argo-cd.git")
	assert.Equal(t, 2, appDir.AppsCount())
	assert.Len(t, appDir.appDirs["test-app-2"], 1)
}

func TestDeleteApp(t *testing.T) {
	// Setup your mocks and expected calls here.

	v2a := NewVcsToArgoMap("vcs-username") // This would be mocked accordingly.
	app1 := &v1alpha1.Application{
		Name: "test-app-1", Namespace: "default",
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argo-cd.git",
				Path:    "test-app-1",
			},
		},
	}
	// Assertions to verify the behavior here.
	app2 := &v1alpha1.Application{
		Name: "test-app-2", Namespace: "default",
		Spec: v1alpha1.ApplicationSpec{
			Source: &v1alpha1.ApplicationSource{
				RepoURL: "https://github.com/argoproj/argo-cd.git",
				Path:    "test-app-2",
			},
		},
	}

	v2a.AddApp(app1)
	v2a.AddApp(app2)
	appDir := v2a.GetAppsInRepo("https://github.com/argoproj/argo-cd.git")

	assert.Equal(t, 2, appDir.AppsCount())
	assert.Len(t, appDir.appDirs["test-app-1"], 1)
	assert.Len(t, appDir.appDirs["test-app-2"], 1)

	v2a.DeleteApp(app2)
	appDir = v2a.GetAppsInRepo("https://github.com/argoproj/argo-cd.git")
	assert.Equal(t, 1, appDir.AppsCount())
	assert.Empty(t, appDir.appDirs["test-app-2"])
}

func TestVcsToArgoMap_AddAppSet(t *testing.T) {
	type args struct {
		app *v1alpha1.ApplicationSet
	}
	tests := map[string]struct {
		name          string
		fields        VcsToArgoMap
		args          args
		expectedCount int
	}{
		"normal process, expect to get the appset stored in the map": {
			fields: NewVcsToArgoMap("dummyuser"),
			args: args{
				app: &v1alpha1.ApplicationSet{
					Spec: v1alpha1.ApplicationSetSpec{
						Template: v1alpha1.ApplicationSetTemplate{
							ApplicationSetTemplateMeta: v1alpha1.ApplicationSetTemplateMeta{},
							Spec: v1alpha1.ApplicationSpec{
								Source: &v1alpha1.ApplicationSource{
									RepoURL: "http://gitnotreal.local/unittest/",
									Path:    "apps/unittest/{{ values.cluster }}",
								},
							},
						},
					},
				},
			},
			expectedCount: 1,
		},
		"invalid appset": {
			fields: NewVcsToArgoMap("vcs-username"),
			args: args{
				app: &v1alpha1.ApplicationSet{
					Spec: v1alpha1.ApplicationSetSpec{
						Template: v1alpha1.ApplicationSetTemplate{
							ApplicationSetTemplateMeta: v1alpha1.ApplicationSetTemplateMeta{},
							Spec:                       v1alpha1.ApplicationSpec{},
						},
					},
				},
			},
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v2a := VcsToArgoMap{
				username:        tt.fields.username,
				mu:              &sync.RWMutex{},
				appDirByRepo:    tt.fields.appDirByRepo,
				appSetDirByRepo: tt.fields.appSetDirByRepo,
			}
			v2a.AddAppSet(tt.args.app)
			assert.Len(t, v2a.appSetDirByRepo, tt.expectedCount)
		})
	}
}

func TestVcsToArgoMap_DeleteAppSet(t *testing.T) {
	// Set up your mocks and expected calls here.

	v2a := NewVcsToArgoMap("vcs-username") // This would be mocked accordingly.
	app1 := &v1alpha1.ApplicationSet{
		Name: "test-app-1", Namespace: "default",
		Spec: v1alpha1.ApplicationSetSpec{
			Template: v1alpha1.ApplicationSetTemplate{
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/argoproj/argo-cd.git",
						Path:    "test-app-1",
					},
				},
			},
		},
	}
	// Assertions to verify the behavior here.
	app2 := &v1alpha1.ApplicationSet{
		Name: "test-app-2", Namespace: "default",
		Spec: v1alpha1.ApplicationSetSpec{
			Template: v1alpha1.ApplicationSetTemplate{
				Spec: v1alpha1.ApplicationSpec{
					Source: &v1alpha1.ApplicationSource{
						RepoURL: "https://github.com/argoproj/argo-cd.git",
						Path:    "test-app-2",
					},
				},
			},
		},
	}

	v2a.AddAppSet(app1)
	v2a.AddAppSet(app2)
	appDir := v2a.GetAppSetsInRepo("https://github.com/argoproj/argo-cd.git")

	assert.Equal(t, 2, appDir.Count())
	assert.Len(t, appDir.appSetDirs["test-app-1"], 1)
	assert.Len(t, appDir.appSetDirs["test-app-2"], 1)

	v2a.DeleteAppSet(app2)
	appDir = v2a.GetAppSetsInRepo("https://github.com/argoproj/argo-cd.git")
	assert.Equal(t, 1, appDir.Count())
	assert.Empty(t, appDir.appSetDirs["test-app-2"])
}
