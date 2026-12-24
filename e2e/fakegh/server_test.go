package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func newTestServer(t *testing.T) (*httptest.Server, *server) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	fixtures := t.TempDir()
	for name, content := range map[string]string{
		"apps/a/cm.yaml": "kind: ConfigMap\n",
		"values/v.yaml":  "color: blue\n",
	} {
		p := filepath.Join(fixtures, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := newServer(t.Context(), fixtures, t.TempDir(), "e2e", "fixtures", "http://example.invalid/e2e/fixtures.git", "bot")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.handler())
	t.Cleanup(srv.Close)
	return srv, s
}

func do(t *testing.T, method, url string, body any, out any) int {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, url, err)
		}
	}
	return resp.StatusCode
}

func TestPullRequestLifecycle(t *testing.T) {
	srv, _ := newTestServer(t)
	repo := srv.URL + "/api/v3/repos/e2e/fixtures"

	var opened struct {
		PullRequest struct {
			Number         int    `json:"number"`
			MergeCommitSHA string `json:"merge_commit_sha"`
			Head           struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
	}
	code := do(t, "POST", srv.URL+"/_e2e/prs", openPullRequest{
		Number: 7, Title: "change", Files: map[string]string{"values/v.yaml": "color: green\n"},
	}, &opened)
	if code != http.StatusCreated {
		t.Fatalf("open pull request: %d", code)
	}
	merge := opened.PullRequest.MergeCommitSHA
	if len(merge) != 40 || opened.PullRequest.Head.SHA == merge {
		t.Fatalf("unexpected shas: %+v", opened.PullRequest)
	}

	var files []struct {
		Filename string `json:"filename"`
	}
	do(t, "GET", repo+"/pulls/7/files", nil, &files)
	if len(files) != 1 || files[0].Filename != "values/v.yaml" {
		t.Fatalf("files = %+v", files)
	}

	// The API redirects to a signed link on the download host, which
	// needs no token and refuses a bad one.
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, repo+"/zipball/"+merge, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	link := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.Contains(link, "/_codeload/e2e/fixtures/zip/"+merge+"?token=") {
		t.Fatalf("zipball: %d to %q, want a 302 to a signed link", resp.StatusCode, link)
	}
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, strings.Replace(link, "token=", "token=x", 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err = http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad token: %d, want 403", resp.StatusCode)
	}
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	want := "e2e-fixtures-" + merge[:7] + "/values/v.yaml"
	var found bool
	for _, f := range zr.File {
		if f.Name == want {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			found = string(got) == "color: green\n"
		}
	}
	if !found {
		t.Fatalf("zipball has no %s with the change", want)
	}

	var c struct {
		ID int64 `json:"id"`
	}
	do(t, "POST", repo+"/issues/7/comments", map[string]string{"body": "first"}, &c)
	do(t, "PATCH", repo+"/issues/comments/"+strconv.FormatInt(c.ID, 10), map[string]string{"body": "second"}, nil)
	do(t, "POST", repo+"/statuses/"+opened.PullRequest.Head.SHA, map[string]string{"state": "success", "context": "kubechecks"}, nil)
	if code := do(t, "POST", srv.URL+"/api/v3/", map[string]string{"query": "x"}, nil); code != http.StatusNotFound {
		t.Errorf("graphql at the REST root: %d, want 404 as on GHES", code)
	}

	var st State
	do(t, "GET", srv.URL+"/_e2e/state", nil, &st)
	if len(st.Comments) != 1 || st.Comments[0].Body != "second" || len(st.Comments[0].History) != 2 {
		t.Errorf("comments = %+v", st.Comments)
	}
	if len(st.Statuses) != 1 || st.Statuses[0].State != "success" {
		t.Errorf("statuses = %+v", st.Statuses)
	}
	if last := st.Calls[len(st.Calls)-1]; last.Path != "/api/v3/" || last.Status != http.StatusNotFound {
		t.Errorf("last call = %+v", last)
	}
}

func TestGraphQLMinimize(t *testing.T) {
	srv, s := newTestServer(t)
	do(t, "POST", srv.URL+"/api/v3/repos/e2e/fixtures/issues/1/comments", map[string]string{"body": "old"}, nil)
	node := s.comments[0].NodeID

	var q struct {
		Data struct {
			Nodes []struct {
				IsMinimized bool `json:"isMinimized"`
			} `json:"nodes"`
		} `json:"data"`
	}
	lookup := map[string]any{"query": "query", "variables": map[string]any{"ids": []string{node}}}
	do(t, "POST", srv.URL+"/api/graphql", lookup, &q)
	if len(q.Data.Nodes) != 1 || q.Data.Nodes[0].IsMinimized {
		t.Fatalf("before: %+v", q)
	}
	do(t, "POST", srv.URL+"/api/graphql", map[string]any{"query": "mutation", "variables": map[string]any{"input": map[string]any{"subjectId": node, "classifier": "OUTDATED"}}}, nil)
	do(t, "POST", srv.URL+"/api/graphql", lookup, &q)
	if !q.Data.Nodes[0].IsMinimized {
		t.Fatalf("after: %+v", q)
	}
}

func TestGitClone(t *testing.T) {
	srv, _ := newTestServer(t)
	dir := filepath.Join(t.TempDir(), "clone")
	out, err := exec.CommandContext(t.Context(), "git", "clone", "--quiet", srv.URL+"/e2e/fixtures.git", dir).CombinedOutput()
	if err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "values", "v.yaml"))
	if err != nil || !strings.Contains(string(b), "blue") {
		t.Fatalf("cloned file: %q, %v", b, err)
	}
}

// Open pull requests are listed, and a commit's statuses come newest first.
func TestListPullsAndStatuses(t *testing.T) {
	srv, _ := newTestServer(t)
	repo := srv.URL + "/api/v3/repos/e2e/fixtures"
	var opened struct {
		PullRequest struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
	}
	for _, n := range []int{9, 3} {
		do(t, "POST", srv.URL+"/_e2e/prs", openPullRequest{Number: n, Files: map[string]string{"values/v.yaml": "color: " + strconv.Itoa(n) + "\n"}}, &opened)
	}
	var pulls []struct {
		Number int `json:"number"`
	}
	do(t, "GET", repo+"/pulls?state=open", nil, &pulls)
	if len(pulls) != 2 || pulls[0].Number != 3 || pulls[1].Number != 9 {
		t.Fatalf("pulls = %+v", pulls)
	}

	sha := opened.PullRequest.Head.SHA
	for _, state := range []string{"pending", "success"} {
		do(t, "POST", repo+"/statuses/"+sha, map[string]string{"state": state, "context": "kubechecks"}, nil)
	}
	var statuses []struct {
		State     string `json:"state"`
		UpdatedAt string `json:"updated_at"`
	}
	do(t, "GET", repo+"/commits/"+sha+"/statuses", nil, &statuses)
	if len(statuses) != 2 || statuses[0].State != "success" || statuses[0].UpdatedAt == "" {
		t.Fatalf("statuses = %+v", statuses)
	}
}
