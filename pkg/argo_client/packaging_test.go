package argo_client

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/git"
)

// writeTree creates files (path -> content) under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}

// symlink creates link -> target, both relative to dir unless target is absolute.
func symlink(t *testing.T, dir, target, link string) {
	t.Helper()
	path := filepath.Join(dir, link)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.Symlink(target, path))
}

// packagingFixture is a repository checkout with a secret file next to it,
// outside the repository root.
type packagingFixture struct {
	repo   *git.Repo
	secret string
}

func newPackagingFixture(t *testing.T) packagingFixture {
	t.Helper()
	parent := t.TempDir()
	secret := filepath.Join(parent, "secret.txt")
	require.NoError(t, os.WriteFile(secret, []byte("outside"), 0o600))
	dir := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	return packagingFixture{repo: &git.Repo{Directory: dir, CloneURL: "https://github.com/org/repo"}, secret: secret}
}

func (f packagingFixture) pack(t *testing.T, source v1alpha1.ApplicationSource, refs []v1alpha1.ApplicationSource) (string, error) {
	t.Helper()
	if source.RepoURL == "" {
		source.RepoURL = f.repo.CloneURL
	}
	dir, err := packageApp(context.Background(), source, refs, f.repo, nil)
	if err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	return dir, err
}

func readPackaged(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, rel))
	require.NoError(t, err, rel)
	return string(data)
}

// Symlinks that resolve inside the repository are packaged with the content
// they point at, files and directories alike, through chains of links.
func TestPackageAppSymlinksInsideRepo(t *testing.T) {
	f := newPackagingFixture(t)
	writeTree(t, f.repo.Directory, map[string]string{
		"app/kustomization.yaml": "resources:\n- deploy.yaml\n- shared\n",
		"common/deploy.yaml":     "kind: Deployment\n",
		"common/dir/cm.yaml":     "kind: ConfigMap\n",
	})
	symlink(t, f.repo.Directory, "../common/deploy.yaml", "app/deploy.yaml")
	symlink(t, f.repo.Directory, "../common/dir", "app/linked-dir")
	symlink(t, f.repo.Directory, "linked-dir", "app/chain")
	symlink(t, f.repo.Directory, "../common/dir", "app/shared")
	symlink(t, f.repo.Directory, "../app", "app/linked-dir-loop") // a cycle

	dir, err := f.pack(t, v1alpha1.ApplicationSource{Path: "app"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "kind: Deployment\n", readPackaged(t, dir, "app/deploy.yaml"))
	assert.Equal(t, "kind: ConfigMap\n", readPackaged(t, dir, "app/linked-dir/cm.yaml"))
	assert.Equal(t, "kind: ConfigMap\n", readPackaged(t, dir, "app/chain/cm.yaml"))
	assert.Equal(t, "kind: ConfigMap\n", readPackaged(t, dir, "app/shared/cm.yaml"))
}

// Symlinks to anything outside the repository are refused, wherever packaging
// meets them.
func TestPackageAppRefusesSymlinksOutsideRepo(t *testing.T) {
	testcases := map[string]struct {
		files  map[string]string
		links  func(f packagingFixture) map[string]string // link -> target
		source v1alpha1.ApplicationSource
	}{
		"file in app dir": {
			files:  map[string]string{"app/kustomization.yaml": "resources: []\n"},
			links:  func(f packagingFixture) map[string]string { return map[string]string{"app/leak.yaml": f.secret} },
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"relative file in app dir": {
			files: map[string]string{"app/kustomization.yaml": "resources: []\n"},
			links: func(packagingFixture) map[string]string {
				return map[string]string{"app/leak.yaml": "../../secret.txt"}
			},
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"directory in app dir": {
			files: map[string]string{"app/kustomization.yaml": "resources: []\n"},
			links: func(f packagingFixture) map[string]string {
				return map[string]string{"app/leak": filepath.Dir(f.secret)}
			},
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"chain leaving the repo": {
			files: map[string]string{"app/kustomization.yaml": "resources: []\n"},
			links: func(f packagingFixture) map[string]string {
				return map[string]string{"app/a.yaml": "../other/b.yaml", "other/b.yaml": f.secret}
			},
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"kustomize resource outside the app dir": {
			files:  map[string]string{"app/kustomization.yaml": "resources:\n- ../base/leak.yaml\n"},
			links:  func(f packagingFixture) map[string]string { return map[string]string{"base/leak.yaml": f.secret} },
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"kustomize patch outside the app dir": {
			files:  map[string]string{"app/kustomization.yaml": "patches:\n- path: ../base/leak.yaml\n"},
			links:  func(f packagingFixture) map[string]string { return map[string]string{"base/leak.yaml": f.secret} },
			source: v1alpha1.ApplicationSource{Path: "app"},
		},
		"helm value file outside the app dir": {
			files: map[string]string{"app/Chart.yaml": "apiVersion: v2\nname: a\nversion: 1.0.0\n"},
			links: func(f packagingFixture) map[string]string { return map[string]string{"shared/leak.yaml": f.secret} },
			source: v1alpha1.ApplicationSource{Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"../shared/leak.yaml"},
			}},
		},
		"helm file dependency": {
			files: map[string]string{
				"app/Chart.yaml": "apiVersion: v2\nname: a\nversion: 1.0.0\ndependencies:\n- name: dep\n  repository: file://../dep\n",
			},
			links: func(f packagingFixture) map[string]string {
				return map[string]string{"dep": filepath.Dir(f.secret)}
			},
			source: v1alpha1.ApplicationSource{Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{}},
		},
	}
	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			f := newPackagingFixture(t)
			writeTree(t, f.repo.Directory, tc.files)
			for link, target := range tc.links(f) {
				symlink(t, f.repo.Directory, target, link)
			}
			dir, err := f.pack(t, tc.source, nil)
			require.Error(t, err, "packaged %s", dir)
		})
	}
}

// Paths may use ../ as long as they stay in the repository, as Argo CD
// allows; paths leaving it are refused.
func TestPackageAppConfinesPaths(t *testing.T) {
	chart := "apiVersion: v2\nname: a\nversion: 1.0.0\n"
	t.Run("inside", func(t *testing.T) {
		f := newPackagingFixture(t)
		writeTree(t, f.repo.Directory, map[string]string{
			"apps/a/Chart.yaml":      chart + "dependencies:\n- name: dep\n  repository: file://../../charts/dep\n",
			"charts/dep/Chart.yaml":  chart,
			"shared/values.yaml":     "a: 1\n",
			"shared/params/file.txt": "x",
			"envs/values.yaml":       "b: 2\n",
		})
		dir, err := f.pack(t, v1alpha1.ApplicationSource{Path: "apps/a", Helm: &v1alpha1.ApplicationSourceHelm{
			ValueFiles:     []string{"../../shared/values.yaml", "/envs/values.yaml"},
			FileParameters: []v1alpha1.HelmFileParameter{{Name: "p", Path: "../../shared/params/file.txt"}},
		}}, nil)
		require.NoError(t, err)
		assert.Equal(t, "a: 1\n", readPackaged(t, dir, "shared/values.yaml"))
		assert.Equal(t, "b: 2\n", readPackaged(t, dir, "envs/values.yaml"))
		assert.Equal(t, "x", readPackaged(t, dir, "shared/params/file.txt"))
		assert.Equal(t, chart, readPackaged(t, dir, "charts/dep/Chart.yaml"))
	})

	outside := map[string]v1alpha1.ApplicationSource{
		"value file": {Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"../../secret.txt"}}},
		"file parameter": {Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{
			FileParameters: []v1alpha1.HelmFileParameter{{Name: "p", Path: "../../secret.txt"}},
		}},
		"ref value file": {Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/../secret.txt"}}},
	}
	for name, source := range outside {
		t.Run(name, func(t *testing.T) {
			f := newPackagingFixture(t)
			writeTree(t, f.repo.Directory, map[string]string{"app/Chart.yaml": chart})
			refs := []v1alpha1.ApplicationSource{{Ref: "values", RepoURL: f.repo.CloneURL}}
			_, err := f.pack(t, source, refs)
			require.ErrorIs(t, err, errOutsideRepo)
		})
	}

	t.Run("helm file dependency", func(t *testing.T) {
		f := newPackagingFixture(t)
		writeTree(t, f.repo.Directory, map[string]string{
			"app/Chart.yaml": chart + "dependencies:\n- name: dep\n  repository: file://../..\n",
		})
		_, err := f.pack(t, v1alpha1.ApplicationSource{Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{}}, nil)
		require.ErrorIs(t, err, errOutsideRepo)
	})

	t.Run("kustomize file", func(t *testing.T) {
		f := newPackagingFixture(t)
		writeTree(t, f.repo.Directory, map[string]string{
			"app/kustomization.yaml": "patches:\n- path: ../../secret.txt\n",
		})
		_, err := f.pack(t, v1alpha1.ApplicationSource{Path: "app"}, nil)
		require.ErrorIs(t, err, errOutsideRepo)
	})
}

// $ref file parameters are packaged and rewritten like $ref value files.
func TestPackageAppRefFileParameters(t *testing.T) {
	f := newPackagingFixture(t)
	writeTree(t, f.repo.Directory, map[string]string{
		"app/Chart.yaml":  "apiVersion: v2\nname: a\nversion: 1.0.0\n",
		"config/cert.pem": "pem",
	})
	source := v1alpha1.ApplicationSource{Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{
		FileParameters: []v1alpha1.HelmFileParameter{{Name: "cert", Path: "$values/config/cert.pem"}},
	}}
	refs := []v1alpha1.ApplicationSource{{Ref: "values", RepoURL: f.repo.CloneURL}}
	dir, err := f.pack(t, source, refs)
	require.NoError(t, err)
	assert.Equal(t, "pem", readPackaged(t, dir, ".refs/values/config/cert.pem"))
	assert.Equal(t, "../.refs/values/config/cert.pem", source.Helm.FileParameters[0].Path)
}

// Files kustomize generators read are packaged when they are outside the app
// directory, as are other file-bearing fields.
func TestPackageAppKustomizeFiles(t *testing.T) {
	f := newPackagingFixture(t)
	writeTree(t, f.repo.Directory, map[string]string{
		"app/kustomization.yaml": `resources:
- ../base
configMapGenerator:
- name: a
  files:
  - ../shared/config.json
  - key=../shared/named.txt
  - ../shared/dir
  envs:
  - ../shared/a.env
- name: b
  env: ../shared/b.env
secretGenerator:
- name: s
  files:
  - ../shared/secret.txt
replacements:
- path: ../shared/replacement.yaml
generators:
- ../shared/generator.yaml
validators:
- ../shared/validator.yaml
openapi:
  path: ../shared/schema.json
helmGlobals:
  chartHome: ../charts
helmCharts:
- name: mychart
  valuesFile: ../shared/values.yaml
  additionalValuesFiles:
  - ../shared/more.yaml
`,
		"base/kustomization.yaml":   "resources:\n- cm.yaml\n",
		"base/cm.yaml":              "kind: ConfigMap\n",
		"shared/config.json":        "{}",
		"shared/named.txt":          "named",
		"shared/dir/one.txt":        "one",
		"shared/a.env":              "A=1",
		"shared/b.env":              "B=1",
		"shared/secret.txt":         "s",
		"shared/replacement.yaml":   "source: {}\n",
		"shared/generator.yaml":     "kind: G\n",
		"shared/validator.yaml":     "kind: V\n",
		"shared/schema.json":        "{}",
		"shared/values.yaml":        "a: 1\n",
		"shared/more.yaml":          "b: 1\n",
		"charts/mychart/Chart.yaml": "apiVersion: v2\nname: mychart\nversion: 1.0.0\n",
	})
	dir, err := f.pack(t, v1alpha1.ApplicationSource{Path: "app"}, nil)
	require.NoError(t, err)
	for _, rel := range []string{
		"base/cm.yaml", "shared/config.json", "shared/named.txt", "shared/dir/one.txt", "shared/a.env",
		"shared/b.env", "shared/secret.txt", "shared/replacement.yaml", "shared/generator.yaml",
		"shared/validator.yaml", "shared/schema.json", "shared/values.yaml", "shared/more.yaml",
		"charts/mychart/Chart.yaml",
	} {
		assert.FileExists(t, filepath.Join(dir, rel))
	}
}

// File parameters and value files that Argo CD resolves itself (URLs, env
// variables, $names that are not refs) are left as they are; a $ref to a
// missing source is an error.
func TestPackageAppHelmPathsLeftToArgo(t *testing.T) {
	f := newPackagingFixture(t)
	writeTree(t, f.repo.Directory, map[string]string{
		"app/Chart.yaml":             "apiVersion: v2\nname: a\nversion: 1.0.0\n",
		"app/envs/myapp-values.yaml": "a: 1\n",
	})
	source := v1alpha1.ApplicationSource{Path: "app", Helm: &v1alpha1.ApplicationSourceHelm{
		ValueFiles: []string{"envs/$ARGOCD_APP_NAME-values.yaml", "$ARGOCD_APP_NAME.yaml"},
		FileParameters: []v1alpha1.HelmFileParameter{
			{Name: "url", Path: "https://example.com/ca.pem"},
			{Name: "env", Path: "certs/$ARGOCD_APP_NAME.pem"},
			{Name: "envref", Path: "$ARGOCD_APP_NAMESPACE/ca.pem"},
		},
	}}
	_, err := f.pack(t, source, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"envs/$ARGOCD_APP_NAME-values.yaml", "$ARGOCD_APP_NAME.yaml"}, source.Helm.ValueFiles)
	assert.Equal(t, "$ARGOCD_APP_NAMESPACE/ca.pem", source.Helm.FileParameters[2].Path)
}

func TestProcessValueReferenceMissingRef(t *testing.T) {
	_, err := processValueReference(context.Background(), v1alpha1.ApplicationSource{}, "$missing/values.yaml",
		map[string]v1alpha1.ApplicationSource{}, nil, nil, t.TempDir(), t.TempDir())
	require.ErrorContains(t, err, "missing")
}

// Inline generators, validators and transformers are YAML, not paths; a chart
// pinned to a repo and version lives under chartHome/<name>-<version>.
func TestPackageAppKustomizeInlineAndVersionedCharts(t *testing.T) {
	f := newPackagingFixture(t)
	writeTree(t, f.repo.Directory, map[string]string{
		"app/kustomization.yaml": `resources:
- cm.yaml
generators:
- |
  apiVersion: builtin
  kind: ConfigMapGenerator
  metadata:
    name: inline
transformers:
- |
  apiVersion: builtin
  kind: LabelTransformer
  metadata:
    name: inline
helmGlobals:
  chartHome: ../charts
helmCharts:
- name: redis
  repo: https://charts.example.com
  version: 17.0.0
`,
		"app/cm.yaml":                          "kind: ConfigMap\n",
		"charts/redis-17.0.0/redis/Chart.yaml": "apiVersion: v2\nname: redis\nversion: 17.0.0\n",
	})
	dir, err := f.pack(t, v1alpha1.ApplicationSource{Path: "app"}, nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, "charts/redis-17.0.0/redis/Chart.yaml"))
}
