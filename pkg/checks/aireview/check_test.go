package aireview

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/git"
)

func TestBuildChangedFilesContent(t *testing.T) {
	tests := []struct {
		name         string
		setupRepo    func(t *testing.T) *git.Repo // nil means no repo
		changedFiles []string
		wantEmpty    bool
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "nil repo returns empty",
			setupRepo:    nil,
			changedFiles: []string{"a.yaml"},
			wantEmpty:    true,
		},
		{
			name:         "no changed files returns empty",
			setupRepo:    func(t *testing.T) *git.Repo { return &git.Repo{Directory: t.TempDir()} },
			changedFiles: nil,
			wantEmpty:    true,
		},
		{
			name: "reads valid file with line numbers",
			setupRepo: func(t *testing.T) *git.Repo {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("key: value\nfoo: bar"), 0644))
				return &git.Repo{Directory: dir}
			},
			changedFiles: []string{"values.yaml"},
			wantContains: []string{"## Changed Files", "### File: `values.yaml`", "   1 | key: value", "   2 | foo: bar"},
		},
		{
			name: "skips nonexistent files",
			setupRepo: func(t *testing.T) *git.Repo {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "exists.yaml"), []byte("hello"), 0644))
				return &git.Repo{Directory: dir}
			},
			changedFiles: []string{"missing.yaml", "exists.yaml"},
			wantContains: []string{"exists.yaml"},
			wantMissing:  []string{"missing.yaml"},
		},
		{
			name: "blocks path traversal with relative path",
			setupRepo: func(t *testing.T) *git.Repo {
				dir := t.TempDir()
				outsideDir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("sensitive"), 0644))
				// Store the traversal path in a temp file so we can retrieve it
				relPath, err := filepath.Rel(dir, filepath.Join(outsideDir, "secret.txt"))
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".relpath"), []byte(relPath), 0644))
				return &git.Repo{Directory: dir}
			},
			changedFiles: nil, // set dynamically below
			wantEmpty:    true,
		},
		{
			name: "blocks path traversal with dot-dot prefix",
			setupRepo: func(t *testing.T) *git.Repo {
				return &git.Repo{Directory: t.TempDir()}
			},
			changedFiles: []string{"../../../etc/passwd"},
			wantEmpty:    true,
		},
		{
			name: "multiple valid files",
			setupRepo: func(t *testing.T) *git.Repo {
				dir := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("a: 1"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("b: 2"), 0644))
				return &git.Repo{Directory: dir}
			},
			changedFiles: []string{"a.yaml", "b.yaml"},
			wantContains: []string{"### File: `a.yaml`", "### File: `b.yaml`"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var repo *git.Repo
			if tt.setupRepo != nil {
				repo = tt.setupRepo(t)
			}

			changedFiles := tt.changedFiles
			// Handle the relative path traversal case dynamically
			if tt.name == "blocks path traversal with relative path" {
				relPathData, err := os.ReadFile(filepath.Join(repo.Directory, ".relpath"))
				require.NoError(t, err)
				changedFiles = []string{string(relPathData)}
			}

			req := checks.Request{
				Repo:         repo,
				ChangedFiles: changedFiles,
			}
			result := buildChangedFilesContent(req)

			if tt.wantEmpty {
				assert.Empty(t, result)
				return
			}
			for _, s := range tt.wantContains {
				assert.Contains(t, result, s)
			}
			for _, s := range tt.wantMissing {
				assert.NotContains(t, result, s)
			}
		})
	}
}

// The prompt leaves out Secrets, like the tools do.
func TestInlineContextLeavesOutSecrets(t *testing.T) {
	diff, manifests := inlineContext(
		"===== /Secret default/db ======\n+password: c2VjcmV0\n===== apps/Deployment default/web ======\n+replicas: 5",
		[]string{
			"apiVersion: v1\nkind: Secret\nmetadata:\n  name: db\ndata:\n  password: c2VjcmV0",
			"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web",
		},
	)
	assert.Contains(t, diff, "replicas: 5")
	assert.NotContains(t, diff, "c2VjcmV0")
	assert.Contains(t, manifests, "Deployment")
	assert.NotContains(t, manifests, "c2VjcmV0")
}

// A CRD-only diff is reported as left out, not as no changes.
func TestInlineContextCRDOnlyDiff(t *testing.T) {
	diff, _ := inlineContext("===== apiextensions.k8s.io/CustomResourceDefinition /foos.example.com ======\n-  field: x", nil)
	assert.Equal(t, "Only CRDs or Secrets changed; their diff is left out.", diff)

	diff, _ = inlineContext("", nil)
	assert.Empty(t, diff)
}

// A changed file that defines a Secret is named but its content left out.
func TestBuildChangedFilesContentLeavesOutSecrets(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.yaml"), []byte("apiVersion: v1\nkind: ConfigMap\n---\napiVersion: v1\nkind: Secret\ndata:\n  password: c2VjcmV0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("replicas: 3\n"), 0o644))

	got := buildChangedFilesContent(checks.Request{Repo: &git.Repo{Directory: dir}, ChangedFiles: []string{"secret.yaml", "values.yaml"}})
	assert.Contains(t, got, "### File: `secret.yaml`\n(left out: it defines a Secret)")
	assert.NotContains(t, got, "c2VjcmV0")
	assert.Contains(t, got, "replicas: 3")
}

// Helm values that define a Secret (e.g. through extraObjects) are named but
// their content left out.
func TestExtractHelmValuesLeavesOutSecrets(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app", "secret-values.yaml"), []byte("extraObjects:\n  - apiVersion: v1\n    kind: Secret\n    stringData:\n      password: hunter2\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app", "values.yaml"), []byte("replicas: 3\n"), 0o644))

	app := v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{
		Path: "app",
		Helm: &v1alpha1.ApplicationSourceHelm{
			Values:     "extraObjects: [{kind: Secret, stringData: {token: inline-secret}}]",
			ValueFiles: []string{"secret-values.yaml", "values.yaml"},
		},
	}}}
	got := extractHelmValues(checks.Request{App: app, Repo: &git.Repo{Directory: dir}})
	assert.NotContains(t, got, "hunter2")
	assert.NotContains(t, got, "inline-secret")
	assert.Contains(t, got, "# Values file: app/secret-values.yaml (left out: it defines a Secret)")
	assert.Contains(t, got, "replicas: 3")
}

// A symlink out of the repo is not followed into the prompt.
func TestRepoFilesDontFollowSymlinksOut(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(outside, []byte("outside-secret"), 0o600))
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "app"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "app", "values.yaml")))
	repo := &git.Repo{Directory: dir}

	assert.NotContains(t, buildChangedFilesContent(checks.Request{Repo: repo, ChangedFiles: []string{"app/values.yaml"}}), "outside-secret")
	app := v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{
		Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"values.yaml"}},
	}}}
	assert.NotContains(t, extractHelmValues(checks.Request{App: app, Repo: repo}), "outside-secret")
}

// Suggestions can only be posted on files present at the head: not on deleted
// files or the old name of a renamed one.
func TestSuggestableFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "apps/b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "apps/b/values.yaml"), []byte("a: 1\n"), 0o600))

	changed := []string{"apps/b/values.yaml", "apps/a/values.yaml", "apps/b"}
	assert.Equal(t, []string{"apps/b/values.yaml"}, suggestableFiles(checks.Request{Repo: &git.Repo{Directory: dir}, ChangedFiles: changed}))
	assert.Equal(t, changed, suggestableFiles(checks.Request{ChangedFiles: changed}), "without a checkout every file is kept")
}
