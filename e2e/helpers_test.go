//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// checkTimeout bounds how long one kubechecks run may take in the suite.
const checkTimeout = 4 * time.Minute

type env struct {
	context       string // kubectl context
	fakeGH        string
	kubechecks    string
	webhookSecret string
	argocdToken   string // kubechecks' Argo CD API token
	kubeconfig    string // kubeconfig for the kind cluster
}

// loadEnv reads e2e/.state/env, written by e2e/scripts/setup.sh. Variables
// already set in the environment win.
func loadEnv(t *testing.T) env {
	t.Helper()
	vals := map[string]string{}
	if f, err := os.Open(filepath.Join(".state", "env")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), "="); ok {
				vals[k] = v
			}
		}
		f.Close()
	}
	get := func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return vals[k]
	}
	e := env{
		context:       get("E2E_CONTEXT"),
		fakeGH:        get("E2E_FAKEGH_URL"),
		kubechecks:    get("E2E_KUBECHECKS_URL"),
		webhookSecret: get("E2E_WEBHOOK_SECRET"),
		argocdToken:   get("E2E_ARGOCD_TOKEN"),
		kubeconfig:    get("E2E_KUBECONFIG"),
	}
	if e.fakeGH == "" || e.kubechecks == "" || e.webhookSecret == "" {
		t.Fatal("e2e environment not set up; run `make e2e` or e2e/scripts/setup.sh first")
	}
	e.waitReady(t, 2*time.Minute)
	return e
}

// Types mirroring the fake GitHub's /_e2e/state.
type (
	call struct {
		Seq    int             `json:"seq"`
		Method string          `json:"method"`
		Path   string          `json:"path"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	commitStatus struct {
		Seq       int    `json:"seq"`
		SHA       string `json:"sha"`
		State     string `json:"state"`
		Context   string `json:"context"`
		TargetURL string `json:"target_url"`
	}
	comment struct {
		ID        int64    `json:"id"`
		Issue     int      `json:"issue"`
		Seq       int      `json:"seq"`
		Updated   int      `json:"updated"`
		Body      string   `json:"body"`
		History   []string `json:"history"`
		Deleted   bool     `json:"deleted"`
		Minimized bool     `json:"minimized"`
	}
	fakeState struct {
		Seq      int            `json:"seq"`
		Calls    []call         `json:"calls"`
		Statuses []commitStatus `json:"statuses"`
		Comments []comment      `json:"comments"`
	}
)

// seq is the newest sequence number in the state; everything recorded later
// has a higher one.
func (s fakeState) seq() int {
	// The server's counter, not the newest call: a handler takes its
	// status or comment seq before its call is recorded, so the calls can
	// lag behind.
	return s.Seq
}

func (s fakeState) callsTo(method, path string) []call {
	var out []call
	for _, c := range s.Calls {
		if c.Method == method && c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func httpJSON(t *testing.T, method, url string, in, out any) {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: %s: %s", method, url, resp.Status, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: decode: %v", method, url, err)
		}
	}
}

func (e env) state(t *testing.T) fakeState {
	t.Helper()
	var s fakeState
	httpJSON(t, http.MethodGet, e.fakeGH+"/_e2e/state", nil, &s)
	return s
}

// pullRequest is a pull request opened on the fake GitHub.
type pullRequest struct {
	Number int
	// Event is the pull_request and repository objects, as GitHub puts them
	// in a webhook.
	PullRequest map[string]any `json:"pull_request"`
	Repository  map[string]any `json:"repository"`
}

func (p pullRequest) headSHA() string {
	return p.PullRequest["head"].(map[string]any)["sha"].(string)
}

type prSpec struct {
	Number       int               `json:"number"`
	Title        string            `json:"title"`
	Base         string            `json:"base,omitempty"`
	Files        map[string]string `json:"files"`
	Delete       []string          `json:"delete,omitempty"`
	ArchiveDelay string            `json:"archive_delay,omitempty"`
}

// openPR commits files on a new branch of the fixtures repository and
// returns the pull request.
func (e env) openPR(t *testing.T, spec prSpec) pullRequest {
	t.Helper()
	if spec.Title == "" {
		spec.Title = t.Name()
	}
	var pr pullRequest
	httpJSON(t, http.MethodPost, e.fakeGH+"/_e2e/prs", spec, &pr)
	pr.Number = spec.Number
	return pr
}

func sign(secret string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// deliver posts a webhook to kubechecks, signed with secret unless it is
// empty, and returns the HTTP status and body.
func (e env) deliver(t *testing.T, event string, payload any, secret string) (int, string) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.kubechecks+"/hooks/github/project", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("e2e-%d", time.Now().UnixNano()))
	if secret != "" {
		req.Header.Set("X-Hub-Signature-256", sign(secret, body))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("deliver %s: %v", event, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func pullRequestEvent(pr pullRequest, action string) map[string]any {
	return map[string]any{
		"action":       action,
		"number":       pr.Number,
		"pull_request": pr.PullRequest,
		"repository":   pr.Repository,
		"sender":       map[string]any{"login": "e2e-author"},
	}
}

func commentEvent(pr pullRequest, body string) map[string]any {
	return map[string]any{
		"action": "created",
		"issue": map[string]any{
			"number":       pr.Number,
			"pull_request": map[string]any{"url": "https://example.invalid/pulls/" + fmt.Sprint(pr.Number)},
		},
		"comment":    map[string]any{"body": body, "user": map[string]any{"login": "e2e-author"}},
		"repository": pr.Repository,
		"sender":     map[string]any{"login": "e2e-author"},
	}
}

// trigger delivers a correctly signed event and checks kubechecks accepted it.
func (e env) trigger(t *testing.T, event string, payload any) {
	t.Helper()
	code, body := e.deliver(t, event, payload, e.webhookSecret)
	if code != http.StatusOK || !strings.Contains(body, "Accepted") {
		t.Fatalf("webhook %s: %d %q, want 200 Accepted", event, code, body)
	}
}

// result is how a kubechecks run on a commit ended.
type result struct {
	State     string // the final commit status
	Comment   string // the report, as last edited
	Pending   bool   // a pending status was set first
	Context   string // the final status's name
	TargetURL string // where the final status links to
	CommentID int64  // the report comment's id
}

// waitForCheck waits for kubechecks to set a final (non-pending) commit
// status on sha after the state sequence number since, then returns it with
// the report comment that run left on the pull request.
func (e env) waitForCheck(t *testing.T, pr pullRequest, since int) result {
	t.Helper()
	sha := pr.headSHA()
	deadline := time.Now().Add(checkTimeout)
	for {
		s := e.state(t)
		var r result
		final := false
		for _, st := range s.Statuses {
			if st.SHA != sha || st.Seq <= since {
				continue
			}
			if st.State == "pending" {
				r.Pending = true
				continue
			}
			r.State, r.Context, r.TargetURL, final = st.State, st.Context, st.TargetURL, true
		}
		if final {
			r.Comment, r.CommentID = reportSince(s, pr.Number, since)
			t.Logf("PR #%d %s: %s", pr.Number, sha[:7], r.State)
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("PR #%d: no final commit status for %s within %s (statuses %+v)", pr.Number, sha[:7], checkTimeout, s.Statuses)
		}
		time.Sleep(2 * time.Second)
	}
}

// reportSince returns the body of the newest report comment created on the
// pull request after since.
func reportSince(s fakeState, number, since int) (string, int64) {
	var body string
	var id int64
	for _, c := range s.Comments {
		if c.Issue == number && c.Seq > since && strings.Contains(c.Body, "Kubechecks e2e Report") {
			body, id = c.Body, c.ID
		}
	}
	return body, id
}

// knownBug skips the rest of a test that fails because of a known bug,
// unless E2E_KNOWN_BUGS (a comma-separated list, or "all") names it.
func knownBug(t *testing.T, name, why string) {
	t.Helper()
	for _, b := range strings.Split(os.Getenv("E2E_KNOWN_BUGS"), ",") {
		if b == name || b == "all" {
			return
		}
	}
	t.Skipf("known bug %q: %s; set E2E_KNOWN_BUGS=%s to run", name, why, name)
}

// requireContains fails the test unless every want occurs in got.
func requireContains(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s does not contain %q", what, w)
		}
	}
	if t.Failed() {
		t.Logf("%s:\n%s", what, got)
	}
}

func (e env) kubectl(ctx context.Context, t *testing.T, args ...string) string {
	t.Helper()
	if e.context != "" {
		args = append([]string{"--context", e.context}, args...)
	}
	out, err := exec.CommandContext(ctx, "kubectl", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("kubectl %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// waitReady waits for kubechecks to answer /ready on its NodePort.
func (e env) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		resp, err := http.Get(e.kubechecks + "/ready")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("kubechecks not ready after %s: %v", timeout, err)
		}
		time.Sleep(2 * time.Second)
	}
}
