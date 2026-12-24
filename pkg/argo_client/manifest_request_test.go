package argo_client

import (
	"context"
	"errors"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testRequestInputs() manifestRequestInputs {
	return manifestRequestInputs{
		settings: &settings.Settings{AppLabelKey: "app.kubernetes.io/instance", TrackingMethod: "annotation", InstallationID: "prod", ControllerNamespace: "argocd"},
		cluster:  &v1alpha1.Cluster{Info: v1alpha1.ClusterInfo{ServerVersion: "1.33", APIVersions: []string{"apps/v1"}}},
		project:  &v1alpha1.AppProject{ObjectMeta: metav1.ObjectMeta{Name: "team"}, Spec: v1alpha1.AppProjectSpec{SourceRepos: []string{"*"}}},
		kustomizeOptions: &v1alpha1.KustomizeOptions{
			BuildOptions: "--enable-helm",
			Versions:     []v1alpha1.KustomizeVersion{{Name: "v5.4", Path: "/custom-tools/kustomize-5.4"}},
		},
		defaultNamespace: "argocd",
	}
}

func TestNewManifestRequest(t *testing.T) {
	src := v1alpha1.ApplicationSource{RepoURL: "https://github.com/org/repo.git", Path: "apps/app", TargetRevision: "main"}
	repo := &v1alpha1.Repository{Repo: src.RepoURL, Username: "bot"}

	single := v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "argocd", Annotations: map[string]string{
			v1alpha1.AnnotationKeyManifestGeneratePaths: ".;../shared",
		}},
		Spec: v1alpha1.ApplicationSpec{Project: "team", Source: &src, Destination: v1alpha1.ApplicationDestination{Namespace: "app-ns"}},
	}
	multi := single
	multi.Spec.Source = nil
	multi.Spec.Sources = v1alpha1.ApplicationSources{src, {RepoURL: src.RepoURL, TargetRevision: "main", Ref: "values"}}

	t.Run("single source", func(t *testing.T) {
		q := newManifestRequest(single, src, repo, testRequestInputs())
		assert.False(t, q.HasMultipleSources)
		assert.Same(t, repo, q.Repo)
		assert.Equal(t, testRequestInputs().kustomizeOptions, q.KustomizeOptions, "Kustomize versions must reach the repo-server")
		assert.Equal(t, ".;../shared", q.AnnotationManifestGeneratePaths)
		assert.Equal(t, "prod", q.InstallationID)
		assert.Equal(t, "app", q.AppName)
		assert.Equal(t, "app-ns", q.Namespace)
		assert.Equal(t, "main", q.Revision)
		assert.Equal(t, "team", q.ProjectName)
		assert.Equal(t, "1.33", q.KubeVersion)
		assert.Equal(t, src, *q.ApplicationSource)
	})
	t.Run("multi source", func(t *testing.T) {
		q := newManifestRequest(multi, src, repo, testRequestInputs())
		assert.True(t, q.HasMultipleSources)
	})
	t.Run("app outside the controller namespace", func(t *testing.T) {
		app := single
		app.Namespace = "team-apps"
		assert.Equal(t, "team-apps_app", newManifestRequest(app, src, repo, testRequestInputs()).AppName)
	})
}

type fakeArgoDB struct {
	db.ArgoDB
	repo    *v1alpha1.Repository
	err     error
	project string
}

func (f *fakeArgoDB) GetRepository(_ context.Context, repoURL, project string) (*v1alpha1.Repository, error) {
	f.project = project
	return f.repo, f.err
}

func TestRepositoryFor(t *testing.T) {
	stored := &v1alpha1.Repository{Repo: "https://github.com/org/repo.git", Username: "bot", Proxy: "http://proxy:3128"}
	found := &fakeArgoDB{repo: stored}
	assert.Same(t, stored, repositoryFor(context.Background(), found, stored.Repo, "team"))
	assert.Equal(t, "team", found.project)

	failing := &fakeArgoDB{err: errors.New("secret unreadable")}
	got := repositoryFor(context.Background(), failing, stored.Repo, "team")
	require.NotNil(t, got)
	assert.Equal(t, &v1alpha1.Repository{Repo: stored.Repo}, got)
}

func TestProxyOnly(t *testing.T) {
	repo := &v1alpha1.Repository{
		Repo: "https://github.com/org/repo.git", Username: "bot", Password: "secret",
		SSHPrivateKey: "key", TLSClientCertData: "cert", Proxy: "http://proxy:3128", NoProxy: "internal",
	}
	assert.Equal(t, &v1alpha1.Repository{Repo: repo.Repo, Proxy: "http://proxy:3128", NoProxy: "internal"}, proxyOnly(repo))
}
