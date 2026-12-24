//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/argo_client"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/git"
	client "github.com/zapier/kubechecks/pkg/kubernetes"
	"github.com/zapier/kubechecks/pkg/vcs"
)

const parityRepoURL = "http://fakegh.e2e.svc.cluster.local/e2e/fixtures.git"

// parityApps are created by the test without a sync policy. Their paths are in
// e2e/testdata/parity, not in the fake GitHub repository, so a render only
// succeeds if Argo CD uses the files kubechecks uploads.
const parityApps = `
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: e2e-parity-plain, namespace: argocd}
spec:
  project: default
  source: {repoURL: "` + parityRepoURL + `", targetRevision: main, path: plain}
  destination: {server: "https://kubernetes.default.svc", namespace: e2e-parity}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: e2e-parity-kustomize, namespace: argocd}
spec:
  project: default
  source: {repoURL: "` + parityRepoURL + `", targetRevision: main, path: kustomize/overlays/e2e}
  destination: {server: "https://kubernetes.default.svc", namespace: e2e-parity}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: e2e-parity-helm, namespace: argocd}
spec:
  project: default
  source:
    repoURL: "` + parityRepoURL + `"
    targetRevision: main
    path: helm/app
    helm:
      releaseName: parity-release
      valueFiles: [values-e2e.yaml]
      parameters: [{name: replicas, value: "2"}]
  destination: {server: "https://kubernetes.default.svc", namespace: e2e-parity}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: e2e-parity-secret, namespace: argocd}
spec:
  project: default
  source: {repoURL: "` + parityRepoURL + `", targetRevision: main, path: secret}
  destination: {server: "https://kubernetes.default.svc", namespace: e2e-parity}
---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: e2e-parity-multi, namespace: argocd}
spec:
  project: default
  sources:
    - repoURL: "` + parityRepoURL + `"
      targetRevision: main
      path: helm/app
      helm:
        valueFiles: [$values/values/multi.yaml]
    - {repoURL: "` + parityRepoURL + `", targetRevision: main, ref: values}
  destination: {server: "https://kubernetes.default.svc", namespace: e2e-parity}
`

// TestManifestsAPIParity renders the same Applications through Argo CD's
// ApplicationService.GetManifestsWithFiles (--argocd-manifests-via-api) and
// through kubechecks' own repo-server request, and requires identical output.
// The kubechecks_get_manifests_path_total metric shows which path was taken.
func TestManifestsAPIParity(t *testing.T) {
	e := loadEnv(t)
	if e.argocdToken == "" || e.kubeconfig == "" {
		t.Fatal("E2E_ARGOCD_TOKEN or E2E_KUBECONFIG missing; re-run e2e/scripts/setup.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	appsFile := filepath.Join(t.TempDir(), "apps.yaml")
	require.NoError(t, os.WriteFile(appsFile, []byte(parityApps), 0o600))
	e.kubectl(ctx, t, "apply", "-f", appsFile)
	t.Cleanup(func() {
		e.kubectl(context.Background(), t, "delete", "--ignore-not-found", "--wait=false", "-f", appsFile)
	})

	k8s, err := client.New(&client.NewClientInput{ClusterType: client.ClusterTypeLOCAL, KubernetesConfigPath: e.kubeconfig})
	require.NoError(t, err)
	serverAddr := e.portForward(ctx, t, "svc/argocd-server", 443)
	repoServerAddr := e.portForward(ctx, t, "svc/argocd-repo-server", 8081)
	newClient := func(viaAPI bool) *argo_client.ArgoClient {
		c, err := argo_client.NewArgoClient(config.ServerConfig{
			ArgoCDServerAddr:         serverAddr,
			ArgoCDToken:              e.argocdToken,
			ArgoCDInsecure:           true,
			ArgoCDNamespace:          "argocd",
			ArgoCDRepositoryEndpoint: repoServerAddr,
			ArgoCDRepositoryInsecure: true,
			ArgoCDManifestsViaAPI:    viaAPI,
		}, k8s)
		require.NoError(t, err)
		return c
	}
	repoServerClient, apiClient := newClient(false), newClient(true)

	repoDir, err := filepath.Abs(filepath.Join("testdata", "parity"))
	require.NoError(t, err)
	getRepo := func(_ context.Context, cloneURL, branch string) (*git.Repo, error) {
		return &git.Repo{Directory: repoDir, CloneURL: cloneURL, BranchName: branch}, nil
	}
	pr := vcs.PullRequest{CloneURL: parityRepoURL, BaseRef: "main", HeadRef: "parity"}

	tests := []struct {
		app      string
		mutate   func(*v1alpha1.Application)
		wantPath string
		wants    []string
	}{
		{app: "e2e-parity-plain", wantPath: "api", wants: []string{`"name":"parity-plain"`, `"kind":"Deployment"`}},
		{app: "e2e-parity-kustomize", wantPath: "api", wants: []string{
			`"name":"parity-app"`, `registry.k8s.io/pause:3.10`, `"env":"e2e"`, `"overlay":"e2e"`, `"name":"parity-parity-config-`,
		}},
		{app: "e2e-parity-helm", wantPath: "api", wants: []string{
			`"greeting":"hello-from-e2e-values"`, `"from":"local-dependency"`, `"replicas":2`,
			`"name":"parity-release-capabilities"`, `"releaseNamespace":"e2e-parity"`, `"hasDeployment":"true"`, `"hasApplication":"true"`,
		}},
		// The API server renders the stored spec, so a spec kubechecks changed
		// in memory (an ApplicationSet generated at the PR head) must not use it.
		{app: "e2e-parity-helm", mutate: func(a *v1alpha1.Application) {
			a.Spec.Source.Helm.Parameters = []v1alpha1.HelmParameter{{Name: "replicas", Value: "3"}}
		}, wantPath: "repo_server", wants: []string{`"replicas":3`}},
		// The API masks Secret data, so the repo-server output is used instead.
		{app: "e2e-parity-secret", wantPath: "repo_server", wants: []string{`"kind":"Secret"`, `not-a-real-password`}},
		{app: "e2e-parity-multi", wantPath: "repo_server", wants: []string{`"greeting":"hello-from-ref-source"`}},
	}
	for _, tc := range tests {
		name := tc.app
		if tc.mutate != nil {
			name += "/spec-changed"
		}
		t.Run(name, func(t *testing.T) {
			app := waitForApp(ctx, t, apiClient, tc.app)
			if tc.mutate != nil {
				tc.mutate(&app)
			}

			want, err := repoServerClient.GetManifests(ctx, tc.app, app, pr, getRepo)
			require.NoError(t, err)

			before := manifestsPathCount(t, tc.app, tc.wantPath)
			got, err := apiClient.GetManifests(ctx, tc.app, app, pr, getRepo)
			require.NoError(t, err)
			assert.Equal(t, before+1, manifestsPathCount(t, tc.app, tc.wantPath), "rendered through the wrong path")

			assert.Equal(t, want, got, "the two paths rendered different manifests")
			joined := strings.Join(got, "\n")
			for _, w := range tc.wants {
				assert.Contains(t, joined, w)
			}
			if t.Failed() {
				t.Logf("repo-server path:\n%s\nAPI path:\n%s", strings.Join(want, "\n"), joined)
			}
		})
	}
}

// waitForApp gets an Application once argocd-server's informer has it.
func waitForApp(ctx context.Context, t *testing.T, c *argo_client.ArgoClient, name string) v1alpha1.Application {
	t.Helper()
	closer, appClient, err := c.GetApplicationClient(ctx)
	require.NoError(t, err)
	defer closer.Close()
	for {
		app, err := appClient.Get(ctx, &application.ApplicationQuery{Name: &name})
		if err == nil {
			return *app
		}
		select {
		case <-ctx.Done():
			t.Fatalf("application %s never appeared: %v", name, err)
		case <-time.After(time.Second):
		}
	}
}

func manifestsPathCount(t *testing.T, app, path string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != "kubechecks_get_manifests_path_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["application"] == app && labels["path"] == path {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

var forwardingFrom = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

// portForward forwards a random local port to target in the argocd namespace
// for the rest of the test and returns the local address.
func (e env) portForward(ctx context.Context, t *testing.T, target string, port int) string {
	t.Helper()
	args := []string{"-n", "argocd", "port-forward", target, fmt.Sprintf(":%d", port)}
	if e.context != "" {
		args = append([]string{"--context", e.context}, args...)
	}
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if m := forwardingFrom.FindStringSubmatch(sc.Text()); m != nil {
			// Keep draining so kubectl never blocks on a full pipe.
			go func() {
				for sc.Scan() {
				}
			}()
			return "127.0.0.1:" + m[1]
		}
	}
	t.Fatalf("kubectl port-forward %s exited: %v", target, sc.Err())
	return ""
}
