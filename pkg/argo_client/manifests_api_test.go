package argo_client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	clusterpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/cluster"
	"github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	repoapiclient "github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/util/tgzstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/git"
	"github.com/zapier/kubechecks/pkg/vcs"
)

var errRepoServerPath = errors.New("repo-server path taken")

// fakeArgoAPI stands in for the Argo CD API client. Only the clients the
// manifest paths use are implemented; NewClusterClient fails with
// errRepoServerPath, so a test can tell which path generateManifests took.
type fakeArgoAPI struct {
	apiclient.Client
	app      *fakeAppClient
	settings *fakeSettingsClient
}

func (f *fakeArgoAPI) NewApplicationClient() (io.Closer, application.ApplicationServiceClient, error) {
	return io.NopCloser(nil), f.app, nil
}

func (f *fakeArgoAPI) NewSettingsClient() (io.Closer, settings.SettingsServiceClient, error) {
	return io.NopCloser(nil), f.settings, nil
}

func (f *fakeArgoAPI) NewClusterClient() (io.Closer, clusterpkg.ClusterServiceClient, error) {
	return nil, nil, errRepoServerPath
}

type fakeSettingsClient struct {
	settings.SettingsServiceClient
	installationID string
}

func (f *fakeSettingsClient) Get(context.Context, *settings.SettingsQuery, ...grpc.CallOption) (*settings.Settings, error) {
	return &settings.Settings{InstallationID: f.installationID}, nil
}

type fakeAppClient struct {
	application.ApplicationServiceClient

	stored   *v1alpha1.Application
	getErr   error
	recvErr  error
	response []string

	getQuery *application.ApplicationQuery
	stream   *fakeManifestStream
}

func (f *fakeAppClient) Get(_ context.Context, q *application.ApplicationQuery, _ ...grpc.CallOption) (*v1alpha1.Application, error) {
	f.getQuery = q
	return f.stored, f.getErr
}

func (f *fakeAppClient) GetManifestsWithFiles(context.Context, ...grpc.CallOption) (application.ApplicationService_GetManifestsWithFilesClient, error) {
	f.stream = &fakeManifestStream{parent: f}
	return f.stream, nil
}

type fakeManifestStream struct {
	grpc.ClientStream
	parent *fakeAppClient
	header *application.ApplicationManifestQueryWithFiles
	data   bytes.Buffer
}

func (s *fakeManifestStream) Send(m *application.ApplicationManifestQueryWithFilesWrapper) error {
	if q := m.GetQuery(); q != nil {
		s.header = q
	}
	if c := m.GetChunk(); c != nil {
		s.data.Write(c.Chunk)
	}
	return nil
}

func (s *fakeManifestStream) CloseAndRecv() (*repoapiclient.ManifestResponse, error) {
	if s.parent.recvErr != nil {
		return nil, s.parent.recvErr
	}
	return &repoapiclient.ManifestResponse{Manifests: s.parent.response}, nil
}

const configMapJSON = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}`

func singleSourceApp() v1alpha1.Application {
	return v1alpha1.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "argocd"},
		Spec: v1alpha1.ApplicationSpec{
			Project: "team",
			Source: &v1alpha1.ApplicationSource{
				RepoURL:        "https://github.com/org/repo.git",
				Path:           "apps/app",
				TargetRevision: "main",
			},
			Destination: v1alpha1.ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "app"},
		},
	}
}

func multiSourceApp() v1alpha1.Application {
	app := singleSourceApp()
	src := *app.Spec.Source
	app.Spec.Source = nil
	app.Spec.Sources = v1alpha1.ApplicationSources{src, {RepoURL: src.RepoURL, TargetRevision: "main", Ref: "values"}}
	return app
}

func TestManifestsAPIEligible(t *testing.T) {
	helmRef := singleSourceApp()
	helmRef.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"values.yaml", "$values/env.yaml"}}
	helmLocal := singleSourceApp()
	helmLocal.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"values.yaml"}}
	oci := singleSourceApp()
	oci.Spec.Source = &v1alpha1.ApplicationSource{RepoURL: "oci://ghcr.io/org/charts", Chart: "app", TargetRevision: "1.0.0"}

	tests := map[string]struct {
		app  v1alpha1.Application
		want bool
	}{
		"single source":          {singleSourceApp(), true},
		"single source, helm":    {helmLocal, true},
		"multi source":           {multiSourceApp(), false},
		"external helm chart":    {oci, false},
		"value file from a $ref": {helmRef, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, reason := manifestsAPIEligible(tc.app, tc.app.Spec.GetSource())
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want, reason == "", "reason %q", reason)
		})
	}
}

func TestStoredAppMatches(t *testing.T) {
	tests := map[string]struct {
		mutate func(stored *v1alpha1.Application)
		want   bool
	}{
		"identical":                 {func(*v1alpha1.Application) {}, true},
		"sync policy differs":       {func(a *v1alpha1.Application) { a.Spec.SyncPolicy = &v1alpha1.SyncPolicy{} }, true},
		"path differs":              {func(a *v1alpha1.Application) { a.Spec.Source.Path = "apps/other" }, false},
		"target revision differs":   {func(a *v1alpha1.Application) { a.Spec.Source.TargetRevision = "v2" }, false},
		"helm parameters differ":    {func(a *v1alpha1.Application) { a.Spec.Source.Helm = &v1alpha1.ApplicationSourceHelm{ReleaseName: "x"} }, false},
		"destination differs":       {func(a *v1alpha1.Application) { a.Spec.Destination.Namespace = "other" }, false},
		"project differs":           {func(a *v1alpha1.Application) { a.Spec.Project = "other" }, false},
		"stored app is multisource": {func(a *v1alpha1.Application) { *a = multiSourceApp() }, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			app := singleSourceApp()
			stored := app.DeepCopy()
			tc.mutate(stored)
			assert.Equal(t, tc.want, storedAppMatches(stored, app, app.Spec.GetSource()))
		})
	}
}

func TestHasCoreSecret(t *testing.T) {
	assert.False(t, hasCoreSecret([]string{configMapJSON}))
	assert.False(t, hasCoreSecret([]string{`{"apiVersion":"bitnami.com/v1alpha1","kind":"SealedSecret"}`}))
	assert.False(t, hasCoreSecret([]string{`{"apiVersion":"external-secrets.io/v1","kind":"Secret"}`}))
	assert.True(t, hasCoreSecret([]string{configMapJSON, `{"apiVersion":"v1","kind":"Secret","data":{"k":"KysrKysrKys="}}`}))
}

// compressedTestFile returns a tgz of a small directory and its checksum.
func compressedTestFile(t *testing.T) (*os.File, []byte, string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cm.yaml"), bytes.Repeat([]byte("x"), 5000), 0o600))
	f, _, checksum, err := tgzstream.CompressFiles(dir, []string{"*"}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { tgzstream.CloseAndDelete(f) })
	content, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return f, content, checksum
}

func TestGenerateManifestsViaAPI(t *testing.T) {
	secretJSON := `{"apiVersion":"v1","kind":"Secret","data":{"k":"KysrKysrKys="}}`

	tests := map[string]struct {
		app            v1alpha1.Application
		mutateStored   func(*v1alpha1.Application)
		getErr         error
		recvErr        error
		installationID string
		response       []string

		wantOK      bool
		wantErr     string
		wantGet     bool
		wantStream  bool
		wantResults []string
	}{
		"renders through the API": {
			app: singleSourceApp(), response: []string{configMapJSON},
			wantOK: true, wantGet: true, wantStream: true, wantResults: []string{configMapJSON},
		},
		"multi-source app is not looked up": {
			app: multiSourceApp(),
		},
		"app missing from Argo CD falls back": {
			app: singleSourceApp(), getErr: status.Error(codes.NotFound, "applications.argoproj.io \"app\" not found"),
			wantGet: true,
		},
		"permission denied on get is an error": {
			app: singleSourceApp(), getErr: status.Error(codes.PermissionDenied, "permission denied"),
			wantGet: true, wantErr: "applications, get",
		},
		"other get errors are returned": {
			app: singleSourceApp(), getErr: status.Error(codes.Unavailable, "connection refused"),
			wantGet: true, wantErr: "connection refused",
		},
		"spec that differs from Argo CD's falls back": {
			app: singleSourceApp(), mutateStored: func(a *v1alpha1.Application) { a.Spec.Source.Path = "apps/old" },
			wantGet: true,
		},
		"installation id falls back": {
			app: singleSourceApp(), installationID: "prod",
			wantGet: true,
		},
		"permission denied on the stream is an error": {
			app: singleSourceApp(), recvErr: status.Error(codes.PermissionDenied, "permission denied"),
			wantGet: true, wantStream: true, wantErr: "applications, get",
		},
		"render errors are returned": {
			app: singleSourceApp(), recvErr: status.Error(codes.Unknown, "kustomize build failed"),
			wantGet: true, wantStream: true, wantErr: "kustomize build failed",
		},
		"output with a Secret falls back": {
			app: singleSourceApp(), response: []string{configMapJSON, secretJSON},
			wantGet: true, wantStream: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			stored := tc.app.DeepCopy()
			if tc.mutateStored != nil {
				tc.mutateStored(stored)
			}
			appClient := &fakeAppClient{stored: stored, getErr: tc.getErr, recvErr: tc.recvErr, response: tc.response}
			a := &ArgoClient{client: &fakeArgoAPI{app: appClient, settings: &fakeSettingsClient{installationID: tc.installationID}}}

			f, content, checksum := compressedTestFile(t)
			manifests, ok, err := a.generateManifestsViaAPI(context.Background(), tc.app, tc.app.Spec.GetSource(), f, checksum)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantResults, manifests)
			assert.Equal(t, tc.wantGet, appClient.getQuery != nil, "Get called")
			assert.Equal(t, tc.wantStream, appClient.stream != nil, "GetManifestsWithFiles called")

			if appClient.getQuery != nil {
				assert.Equal(t, "app", appClient.getQuery.GetName())
				assert.Equal(t, "argocd", appClient.getQuery.GetAppNamespace())
				// A project makes Argo CD answer NotFound, not PermissionDenied, for a missing app.
				assert.Equal(t, []string{"team"}, appClient.getQuery.GetProjects())
			}
			if s := appClient.stream; s != nil {
				require.NotNil(t, s.header)
				assert.Equal(t, "app", s.header.GetName())
				assert.Equal(t, "argocd", s.header.GetAppNamespace())
				assert.Equal(t, "team", s.header.GetProject())
				assert.Equal(t, checksum, s.header.GetChecksum())
				assert.Equal(t, content, s.data.Bytes(), "streamed file differs from the tgz")
			}
		})
	}
}

// TestGenerateManifests_PathSelection drives generateManifests end to end
// with a fake Argo CD API whose cluster client fails, so reaching the
// repo-server path shows up as errRepoServerPath.
func TestGenerateManifests_PathSelection(t *testing.T) {
	oci := singleSourceApp()
	oci.Spec.Source = &v1alpha1.ApplicationSource{RepoURL: "oci://ghcr.io/org/charts", Chart: "app", TargetRevision: "1.0.0"}

	tests := map[string]struct {
		app     v1alpha1.Application
		viaAPI  bool
		wantAPI bool
	}{
		"single source uses the API":          {app: singleSourceApp(), viaAPI: true, wantAPI: true},
		"flag off forces the repo-server":     {app: singleSourceApp(), viaAPI: false},
		"multi source uses the repo-server":   {app: multiSourceApp(), viaAPI: true},
		"external chart uses the repo-server": {app: oci, viaAPI: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repoDir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "apps/app"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(repoDir, "apps/app/cm.yaml"), []byte("kind: ConfigMap\n"), 0o600))
			getRepo := func(context.Context, string, string) (*git.Repo, error) {
				return &git.Repo{Directory: repoDir, CloneURL: "https://github.com/org/repo.git"}, nil
			}

			appClient := &fakeAppClient{stored: tc.app.DeepCopy(), response: []string{configMapJSON}}
			a := &ArgoClient{
				client: &fakeArgoAPI{app: appClient, settings: &fakeSettingsClient{}},
				cfg:    config.ServerConfig{ArgoCDManifestsViaAPI: tc.viaAPI},
			}

			app, contentRefs, refs := sourcesToRender(tc.app, vcs.PullRequest{CloneURL: "https://github.com/org/repo.git", BaseRef: "main", HeadRef: "feature"})
			manifests, err := a.generateManifests(context.Background(), app, contentRefs[0], refs, vcs.PullRequest{}, getRepo)
			if tc.wantAPI {
				require.NoError(t, err)
				assert.Equal(t, []string{configMapJSON}, manifests)
				assert.NotNil(t, appClient.stream)
			} else {
				require.ErrorIs(t, err, errRepoServerPath)
				assert.Nil(t, appClient.getQuery, "Argo CD API consulted")
			}
		})
	}
}
