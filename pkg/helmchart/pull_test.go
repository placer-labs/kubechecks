package helmchart

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/registry"
	repo "helm.sh/helm/v4/pkg/repo/v1"
)

// isolateHelmEnv points every helm home directory at a temp dir so tests never
// read or write the developer's real helm config and caches.
func isolateHelmEnv(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HELM_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("HELM_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("HELM_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("HELM_CONTENT_CACHE", filepath.Join(home, "content"))
}

// packageTestChart writes a chart archive with helm's own packaging code and
// returns its metadata and path.
func packageTestChart(t *testing.T, name, version string) (*chart.Metadata, string) {
	t.Helper()
	md := &chart.Metadata{APIVersion: chart.APIVersionV2, Name: name, Version: version}
	c := &chart.Chart{
		Metadata: md,
		Templates: []*common.File{
			{Name: "templates/cm.yaml", Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: test\n")},
		},
	}
	path, err := chartutil.Save(c, t.TempDir())
	require.NoError(t, err)
	return md, path
}

func digestOf(b []byte) string {
	return godigest.FromBytes(b).String()
}

func assertPulledChart(t *testing.T, cache *Cache, dir, repoURL, name, version string) {
	t.Helper()
	want, err := cache.chartPath(repoURL, name, version)
	require.NoError(t, err)
	assert.Equal(t, want, dir)
	files, err := cache.ListFiles(repoURL, name, version)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"Chart.yaml", filepath.Join("templates", "cm.yaml")}, files)
	content, err := cache.ReadFile(repoURL, name, version, "templates/cm.yaml")
	require.NoError(t, err)
	assert.Contains(t, content, "kind: ConfigMap")
}

func TestCache_EnsureChart_HTTPRepo(t *testing.T) {
	isolateHelmEnv(t)

	md, chartPath := packageTestChart(t, "podinfo", "1.2.3")
	chartBytes, err := os.ReadFile(chartPath)
	require.NoError(t, err)

	var downloads int
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	index := repo.NewIndexFile()
	require.NoError(t, index.MustAdd(md, filepath.Base(chartPath), srv.URL, digestOf(chartBytes)))
	indexPath := filepath.Join(t.TempDir(), "index.yaml")
	require.NoError(t, index.WriteFile(indexPath, 0o600))

	mux.HandleFunc("/index.yaml", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, indexPath)
	})
	mux.HandleFunc("/"+filepath.Base(chartPath), func(w http.ResponseWriter, _ *http.Request) {
		downloads++
		_, _ = w.Write(chartBytes)
	})

	cache, err := NewCache(t.TempDir())
	require.NoError(t, err)

	dir, err := cache.EnsureChart(srv.URL, "podinfo", "1.2.3")
	require.NoError(t, err)
	assertPulledChart(t, cache, dir, srv.URL, "podinfo", "1.2.3")
	assert.Equal(t, 1, downloads)

	// A second call is served from the cache without touching the repo.
	dir2, err := cache.EnsureChart(srv.URL, "podinfo", "1.2.3")
	require.NoError(t, err)
	assert.Equal(t, dir, dir2)
	assert.Equal(t, 1, downloads)

	_, err = cache.EnsureChart(srv.URL, "podinfo", "9.9.9")
	assert.ErrorContains(t, err, "podinfo@9.9.9")
}

// fakeOCIRegistry serves one chart over the read-only part of the OCI
// distribution API that `helm pull` uses. Like a private registry, it answers
// 401 with a Basic challenge until the client sends the expected credentials.
type fakeOCIRegistry struct {
	repository string
	tag        string
	auth       string
	manifest   []byte
	blobs      map[string][]byte
	served     int
}

func newFakeOCIRegistry(t *testing.T, repository, auth string, md *chart.Metadata, chartBytes []byte) *fakeOCIRegistry {
	t.Helper()
	config, err := json.Marshal(md)
	require.NoError(t, err)
	manifest, err := json.Marshal(ocispec.Manifest{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Config:        ocispec.Descriptor{MediaType: registry.ConfigMediaType, Digest: godigest.FromBytes(config), Size: int64(len(config))},
		Layers:        []ocispec.Descriptor{{MediaType: registry.ChartLayerMediaType, Digest: godigest.FromBytes(chartBytes), Size: int64(len(chartBytes))}},
	})
	require.NoError(t, err)
	return &fakeOCIRegistry{
		repository: repository,
		auth:       auth,
		tag:        md.Version,
		manifest:   manifest,
		blobs:      map[string][]byte{digestOf(config): config, digestOf(chartBytes): chartBytes},
	}
}

func (f *fakeOCIRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != f.auth {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path != "/v2/" {
		f.served++
	}
	prefix := "/v2/" + f.repository + "/"
	switch {
	case r.URL.Path == "/v2/":
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(r.URL.Path, prefix+"manifests/"):
		ref := strings.TrimPrefix(r.URL.Path, prefix+"manifests/")
		if ref != f.tag && ref != digestOf(f.manifest) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", digestOf(f.manifest))
		w.Header().Set("Content-Length", strconv.Itoa(len(f.manifest)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(f.manifest)
		}
	case strings.HasPrefix(r.URL.Path, prefix+"blobs/"):
		blob, ok := f.blobs[strings.TrimPrefix(r.URL.Path, prefix+"blobs/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(blob)
		}
	default:
		http.NotFound(w, r)
	}
}

func TestCache_EnsureChart_OCIRegistry(t *testing.T) {
	// Dummy test credentials, encoded at runtime.
	userPass := base64.StdEncoding.EncodeToString([]byte("user:pass"))

	tests := map[string]struct {
		registryAuth string
		credentials  string
	}{
		"credentials from the helm registry config": {
			registryAuth: "Basic " + userPass,
			credentials:  `{"auths":{"%s":{"auth":"` + userPass + `"}}}`,
		},
		// Helm 3 special-cased an empty config file; Helm 4 relies on oras-go
		// (v2.7+) treating it as empty, so guard that.
		"empty helm registry config, anonymous registry": {
			registryAuth: "",
			credentials:  "",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			isolateHelmEnv(t)

			md, chartPath := packageTestChart(t, "envoy", "0.4.0")
			chartBytes, err := os.ReadFile(chartPath)
			require.NoError(t, err)

			reg := newFakeOCIRegistry(t, "charts/envoy", tc.registryAuth, md, chartBytes)
			srv := httptest.NewTLSServer(reg)
			t.Cleanup(srv.Close)
			host := strings.TrimPrefix(srv.URL, "https://")

			credsFile := filepath.Join(t.TempDir(), "config.json")
			credentials := tc.credentials
			if credentials != "" {
				credentials = fmt.Sprintf(credentials, host)
			}
			require.NoError(t, os.WriteFile(credsFile, []byte(credentials), 0o600))
			t.Setenv("HELM_REGISTRY_CONFIG", credsFile)

			cache, err := NewCache(t.TempDir())
			require.NoError(t, err)
			cache.registryOpts = []registry.ClientOption{registry.ClientOptHTTPClient(srv.Client())}

			dir, err := cache.EnsureChart("oci://"+host+"/charts/", "envoy", "0.4.0")
			require.NoError(t, err)
			assertPulledChart(t, cache, dir, "oci://"+host+"/charts/", "envoy", "0.4.0")
			assert.Positive(t, reg.served, "no authenticated registry requests")

			_, err = cache.EnsureChart("oci://"+host+"/charts", "envoy", "9.9.9")
			assert.ErrorContains(t, err, "envoy@9.9.9")
		})
	}
}

func TestParseDependencies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Chart.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: v2
name: umbrella
version: 1.0.0
dependencies:
  -
  - name: redis
    version: 1.2.3
    repository: oci://registry.example.com/charts
`), 0o600))

	deps, err := ParseDependencies(path)
	require.NoError(t, err)
	require.Len(t, deps, 1)
	assert.Equal(t, chart.Dependency{Name: "redis", Version: "1.2.3", Repository: "oci://registry.example.com/charts"}, *deps[0])

	_, err = ParseDependencies(filepath.Join(t.TempDir(), "missing.yaml"))
	assert.Error(t, err)
}
