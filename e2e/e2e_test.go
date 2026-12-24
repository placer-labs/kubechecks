//go:build e2e

// Package e2e runs kubechecks against Argo CD and a fake GitHub on a kind
// cluster. Set it up with `make e2e` (or e2e/scripts/setup.sh), then:
//
//	go test -tags e2e -count=1 -v ./e2e/...
//
// Each test uses its own pull request number, so they can be re-run against
// the same cluster.
package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// prNumber gives each run of the suite fresh pull request numbers, so
// re-running against a live cluster does not reuse old comments.
func prNumber(n int) int {
	return int(time.Now().Unix()%100000)*100 + n
}

func TestWebhookSignatureRequired(t *testing.T) {
	e := loadEnv(t)
	pr := e.openPR(t, prSpec{
		Number: prNumber(1),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("unsigned", "")},
	})
	before := e.state(t).seq()

	for name, secret := range map[string]string{"unsigned": "", "wrong secret": "not-the-secret"} {
		code, body := e.deliver(t, "pull_request", pullRequestEvent(pr, "opened"), secret)
		if code != http.StatusUnauthorized {
			t.Errorf("%s webhook: %d %q, want 401", name, code, body)
		}
	}

	// Give a wrongly accepted check time to reach the API before looking.
	time.Sleep(5 * time.Second)
	prefix := fmt.Sprintf("/api/v3/repos/e2e/fixtures/pulls/%d", pr.Number)
	for _, c := range e.state(t).Calls {
		if c.Seq > before && strings.HasPrefix(c.Path, prefix) {
			t.Errorf("kubechecks acted on a rejected webhook: %s %s", c.Method, c.Path)
		}
	}
}

func TestPlainManifestChange(t *testing.T) {
	e := loadEnv(t)
	pr := e.openPR(t, prSpec{
		Number: prNumber(2),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("green", "")},
	})
	since := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))

	r := e.waitForCheck(t, pr, since)
	if r.State != "success" {
		t.Errorf("commit status %q, want success", r.State)
	}
	if !r.Pending {
		t.Error("no pending status was set while the check ran")
	}
	st := e.state(t)
	if !hasStatusDescribed(st, pr.headSHA(), since, "pending", "Queued") || !hasStatusDescribed(st, pr.headSHA(), since, "pending", "Running") {
		t.Error("the check was not reported as queued and then running")
	}
	if r.Context != "kubechecks (e2e)" {
		t.Errorf("commit status context %q, want %q", r.Context, "kubechecks (e2e)")
	}
	if want := fmt.Sprintf("#issuecomment-%d", r.CommentID); r.CommentID == 0 || !strings.HasSuffix(r.TargetURL, want) {
		t.Errorf("commit status links to %q, want the report comment (%s)", r.TargetURL, want)
	}
	requireContains(t, "report", r.Comment, "e2e-plain", "-  color: blue", "+  color: green")
	if strings.Contains(r.Comment, "e2e-helm-multi") {
		t.Error("report includes e2e-helm-multi, which tracks another branch")
	}

	requireArchiveFromSignedLink(t, e.state(t), since)
}

// requireArchiveFromSignedLink checks kubechecks asked the API for the archive
// with its token, then downloaded the signed link it was sent to without one.
func requireArchiveFromSignedLink(t *testing.T, s fakeState, since int) {
	t.Helper()
	var asked, downloaded bool
	for _, c := range s.Calls {
		if c.Seq <= since || c.Method != http.MethodGet {
			continue
		}
		switch {
		case strings.HasPrefix(c.Path, "/api/v3/repos/e2e/fixtures/zipball/"):
			asked = true
			if !c.Auth {
				t.Errorf("%s was sent without a token", c.Path)
			}
		case strings.HasPrefix(c.Path, "/_codeload/"):
			downloaded = downloaded || c.Status == http.StatusOK
			if c.Auth {
				t.Errorf("%s was sent an Authorization header", c.Path)
			}
		}
	}
	if !asked || !downloaded {
		t.Errorf("archive link asked for: %v, downloaded: %v; want both", asked, downloaded)
	}
}

func TestKustomizeBaseChange(t *testing.T) {
	e := loadEnv(t)
	// The app's path is the overlay; the change is in the base it includes.
	pr := e.openPR(t, prSpec{
		Number: prNumber(3),
		Files: map[string]string{"apps/kustomize/base/configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: kustomize-settings
data:
  tier: changed-in-base
`},
	})
	since := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))

	r := e.waitForCheck(t, pr, since)
	if r.State != "success" {
		t.Errorf("commit status %q, want success", r.State)
	}
	requireContains(t, "report", r.Comment, "e2e-kustomize", "-  tier: base", "+  tier: changed-in-base")
}

func TestPolicyFailure(t *testing.T) {
	e := loadEnv(t)
	pr := e.openPR(t, prSpec{
		Number: prNumber(4),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("blue", "true")},
	})
	since := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))

	r := e.waitForCheck(t, pr, since)
	if r.State != "failure" {
		t.Errorf("commit status %q, want failure", r.State)
	}
	requireContains(t, "report", r.Comment, "e2e-plain", "ConfigMap plain-settings carries the e2e deny label")
}

// A change to a values file reached through a $ref source is picked up for
// the multi-source app, and checking it again still renders it. Rendering
// used to rewrite the Application's value files in place (packageApp), so
// the second check of the same app failed to package it.
//
// e2e-helm-multi tracks the multi branch, so this is the only test that
// renders it: on a kubechecks with the packageApp bug, re-running the suite
// against a kept cluster relies on the shutdown test having replaced the pod.
func TestMultiSourceRefValuesChangeAndRecheck(t *testing.T) {
	e := loadEnv(t)
	pr := e.openPR(t, prSpec{
		Number: prNumber(5),
		Base:   "multi",
		Files: map[string]string{"values/helm-multi.yaml": `# Read by the e2e-helm-multi Application through its $values ref source.
greeting: changed-through-ref
`},
	})

	for i, trigger := range []struct {
		event   string
		payload any
	}{
		{"pull_request", pullRequestEvent(pr, "opened")},
		{"issue_comment", commentEvent(pr, "kubechecks again")},
	} {
		since := e.state(t).seq()
		e.trigger(t, trigger.event, trigger.payload)
		r := e.waitForCheck(t, pr, since)
		if r.State != "success" {
			t.Errorf("run %d (%s): commit status %q, want success", i+1, trigger.event, r.State)
		}
		requireContains(t, fmt.Sprintf("run %d report", i+1), r.Comment,
			"e2e-helm-multi", `-  greeting: hello-from-ref`, `+  greeting: changed-through-ref`)
	}
}

func plainConfigMap(color, deny string) string {
	labels := ""
	if deny != "" {
		labels = fmt.Sprintf("  labels:\n    e2e.kubechecks.io/deny: %q\n", deny)
	}
	return fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: plain-settings
%sdata:
  color: %s
`, labels, color)
}

// Checking a pull request again hides the previous report. kubechecks does
// that over GraphQL, which GitHub Enterprise Server serves at /api/graphql.
func TestOutdatedReportHidden(t *testing.T) {
	e := loadEnv(t)
	pr := e.openPR(t, prSpec{
		Number: prNumber(6),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("purple", "")},
	})
	first := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))
	e.waitForCheck(t, pr, first)
	second := e.state(t).seq()
	e.trigger(t, "issue_comment", commentEvent(pr, "kubechecks again"))
	e.waitForCheck(t, pr, second)

	s := e.state(t)
	for _, c := range s.Calls {
		if c.Seq > second && c.Method == http.MethodPost && c.Path == "/api/v3/" {
			t.Errorf("GraphQL request sent to the REST base URL %s (HTTP %d)", c.Path, c.Status)
		}
	}
	for _, c := range s.Comments {
		if c.Issue == pr.Number && c.Seq > first && c.Seq < second && !c.Minimized {
			t.Errorf("report %d from the first run was not hidden", c.ID)
		}
	}
}

// hasStatusDescribed is hasStatus for a status with the given description,
// such as "Queued" or "Running", which GitHub both shows as pending.
func hasStatusDescribed(s fakeState, sha string, since int, state, description string) bool {
	for _, st := range s.Statuses {
		if st.SHA == sha && st.Seq > since && st.State == state && st.Description == description {
			return true
		}
	}
	return false
}

func hasStatus(s fakeState, sha string, since int, state string) bool {
	for _, st := range s.Statuses {
		if st.SHA == sha && st.Seq > since && st.State == state {
			return true
		}
	}
	return false
}

// An Application created after kubechecks started, on the fake GitHub's
// self-hosted URL and tracking HEAD, is checked when a pull request into the
// default branch changes its files.
func TestApplicationCreatedAfterStartup(t *testing.T) {
	e := loadEnv(t)
	n := prNumber(8)
	name := fmt.Sprintf("e2e-late-%d", n)
	manifest := fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: %s
  namespace: argocd
spec:
  project: default
  source:
    repoURL: http://fakegh.e2e.svc.cluster.local/e2e/fixtures.git
    targetRevision: HEAD
    path: apps/plain
  destination:
    server: https://kubernetes.default.svc
    namespace: e2e-plain
`, name)
	path := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	e.kubectl(t.Context(), t, "apply", "-f", path)
	t.Cleanup(func() {
		e.kubectl(context.Background(), t, "-n", "argocd", "delete", "application", name, "--wait=false")
	})
	// let the watcher see it
	time.Sleep(5 * time.Second)

	pr := e.openPR(t, prSpec{
		Number: n,
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("late", "")},
	})
	since := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))

	r := e.waitForCheck(t, pr, since)
	requireContains(t, "report", r.Comment, name, "e2e-plain")
}

// Deleting the kubechecks pod while it checks a pull request must not leave
// the commit status pending: on SIGTERM the in-flight check is cancelled and
// reports a final status before the pod goes. A pull request whose webhook
// never arrived is checked when the new pod starts (KUBECHECKS_CATCHUP_REPOS).
//
// Runs last: it replaces the kubechecks pod.
func TestShutdownMidCheckSettlesStatus(t *testing.T) {
	e := loadEnv(t)
	// Numbered before the interrupted one, so the catch-up checks it first.
	missed := e.openPR(t, prSpec{
		Number: prNumber(7),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("missed", "")},
	})
	pr := e.openPR(t, prSpec{
		Number: prNumber(9),
		Files:  map[string]string{"apps/plain/configmap.yaml": plainConfigMap("orange", "")},
		// Holds the archive download, so the check is in flight when the
		// pod is deleted. Longer than the pod's termination grace period.
		ArchiveDelay: "5m",
	})
	since := e.state(t).seq()
	e.trigger(t, "pull_request", pullRequestEvent(pr, "opened"))

	// Wait until the check is running, not just queued.
	deadline := time.Now().Add(time.Minute)
	for !hasStatusDescribed(e.state(t), pr.headSHA(), since, "pending", "Running") {
		if time.Now().After(deadline) {
			t.Fatal("the check never set a pending status")
		}
		time.Sleep(time.Second)
	}

	pod := e.kubectl(t.Context(), t, "-n", "kubechecks", "get", "pod", "-l", "app.kubernetes.io/name=kubechecks",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[0].metadata.name}")
	t.Logf("deleting %s mid-check", pod)
	start := time.Now()
	e.kubectl(t.Context(), t, "-n", "kubechecks", "delete", "pod", pod, "--wait=false")
	t.Cleanup(func() { e.waitReady(t, 3*time.Minute) })

	r := e.waitForCheck(t, pr, since)
	t.Logf("final status %q %s after the delete", r.State, time.Since(start).Round(time.Second))
	if r.State == "success" {
		t.Errorf("commit status %q for a check that never finished", r.State)
	}

	r = e.waitForCheck(t, missed, since)
	if r.State != "success" {
		t.Errorf("missed pull request: commit status %q, want success", r.State)
	}
	requireContains(t, "missed pull request report", r.Comment, "e2e-plain", "+  color: missed")
}
