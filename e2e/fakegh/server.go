package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/cgi"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Call is one request the fake received, in arrival order.
type Call struct {
	Seq    int             `json:"seq"`
	Time   time.Time       `json:"time"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	// Auth is set when the request carried an Authorization header.
	Auth bool `json:"auth,omitempty"`
}

// Status is a commit status kubechecks set.
type Status struct {
	Seq         int       `json:"seq"`
	Time        time.Time `json:"time"`
	SHA         string    `json:"sha"`
	State       string    `json:"state"`
	Description string    `json:"description"`
	Context     string    `json:"context"`
	TargetURL   string    `json:"target_url"`
}

// Comment is an issue comment, with every body it has had.
type Comment struct {
	ID        int64    `json:"id"`
	NodeID    string   `json:"node_id"`
	Issue     int      `json:"issue"`
	Seq       int      `json:"seq"`     // when it was created
	Updated   int      `json:"updated"` // when it last changed
	Body      string   `json:"body"`
	History   []string `json:"history"`
	Deleted   bool     `json:"deleted"`
	Minimized bool     `json:"minimized"`
}

// PullRequest is the state of one pull request, set up by a test.
type PullRequest struct {
	Number   int      `json:"number"`
	Title    string   `json:"title"`
	Base     string   `json:"base"`
	Branch   string   `json:"branch"`
	BaseSHA  string   `json:"base_sha"`
	HeadSHA  string   `json:"head_sha"`
	MergeSHA string   `json:"merge_sha"`
	Files    []string `json:"files"`
	Labels   []string `json:"labels"`
	// ArchiveDelay holds zipball downloads for this pull request, so a test
	// can catch a check in flight.
	ArchiveDelay Duration `json:"archive_delay"`
}

// Duration is a time.Duration that reads and writes as a string like "90s".
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s == "" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	*d = Duration(v)
	return err
}

// State is everything a test can assert on.
type State struct {
	// Seq is the newest sequence number handed out, including to statuses
	// and comments whose call is not recorded yet.
	Seq      int       `json:"seq"`
	Calls    []Call    `json:"calls"`
	Statuses []Status  `json:"statuses"`
	Comments []Comment `json:"comments"`
}

type server struct {
	owner, repo string
	cloneURL    string // what Argo CD Applications and webhooks name the repo by
	user        string // login of the token's user
	fixtures    *gitRepo
	gitRoot     string // GIT_PROJECT_ROOT for git http-backend
	// codeloadHost is where zipball links point; empty means the request's host.
	codeloadHost string

	mu       sync.Mutex
	seq      int
	calls    []Call
	statuses []Status
	comments []*Comment
	prs      map[int]*PullRequest
	nextID   int64
}

func (s *server) next() int {
	s.seq++
	return s.seq
}

func (s *server) handler() http.Handler {
	api := http.NewServeMux()
	repo := "/api/v3/repos/{owner}/{repo}"
	api.HandleFunc("GET /api/v3/user", s.getUser)
	api.HandleFunc("GET "+repo, s.getRepo)
	api.HandleFunc("GET "+repo+"/pulls", s.listPulls)
	api.HandleFunc("GET "+repo+"/pulls/{n}", s.getPull)
	api.HandleFunc("GET "+repo+"/pulls/{n}/files", s.getPullFiles)
	api.HandleFunc("GET "+repo+"/pulls/{n}/comments", s.emptyList)
	api.HandleFunc("POST "+repo+"/pulls/{n}/reviews", s.created)
	api.HandleFunc("GET "+repo+"/zipball/{sha}", s.getZipball)
	api.HandleFunc("GET "+repo+"/issues/{n}/comments", s.listComments)
	api.HandleFunc("POST "+repo+"/issues/{n}/comments", s.createComment)
	api.HandleFunc("PATCH "+repo+"/issues/comments/{id}", s.updateComment)
	api.HandleFunc("DELETE "+repo+"/issues/comments/{id}", s.deleteComment)
	api.HandleFunc("POST "+repo+"/statuses/{sha}", s.createStatus)
	api.HandleFunc("GET "+repo+"/commits/{sha}/statuses", s.listStatuses)
	api.HandleFunc("GET "+repo+"/hooks", s.emptyList)
	api.HandleFunc("POST "+repo+"/hooks", s.created)
	// GitHub Enterprise Server serves GraphQL at /api/graphql. Anything posted
	// elsewhere gets GHES's 404, so a client pointed at the wrong path fails
	// here as it would there, and the call log shows where it went.
	api.HandleFunc("POST /api/graphql", s.graphql)

	git := &cgi.Handler{
		Path: gitPath(),
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + s.gitRoot, "GIT_HTTP_EXPORT_ALL=1"},
	}

	mux := http.NewServeMux()
	mux.Handle("/api/", s.record(api))
	// Stands in for codeload.github.com, which serves the pre-signed archive
	// links the API redirects to.
	codeload := http.NewServeMux()
	codeload.HandleFunc("GET /_codeload/{owner}/{repo}/zip/{sha}", s.getCodeload)
	mux.Handle("/_codeload/", s.record(codeload))
	mux.Handle("/"+s.owner+"/", git)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("POST /_e2e/prs", s.openPull)
	mux.HandleFunc("GET /_e2e/state", s.getState)
	return mux
}

func gitPath() string {
	if p, err := exec.LookPath("git"); err == nil {
		return p
	}
	return "/usr/bin/git"
}

// statusWriter remembers the status code a handler wrote.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// record logs every API call, with its JSON body, once the handler is done.
func (s *server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(sw, r)

		c := Call{Time: time.Now().UTC(), Method: r.Method, Path: r.URL.Path, Status: sw.code, Auth: r.Header.Get("Authorization") != ""}
		if json.Valid(body) {
			c.Body = body
		}
		s.mu.Lock()
		c.Seq = s.next()
		s.calls = append(s.calls, c)
		s.mu.Unlock()
		log.Printf("%s %s -> %d", r.Method, r.URL.Path, sw.code)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("encode response: %v", err)
	}
}

func notFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (s *server) ownRepo(r *http.Request) bool {
	return r.PathValue("owner") == s.owner && r.PathValue("repo") == s.repo
}

func (s *server) repoJSON() map[string]any {
	return map[string]any{
		"id":             1,
		"name":           s.repo,
		"full_name":      s.owner + "/" + s.repo,
		"owner":          map[string]any{"login": s.owner},
		"clone_url":      s.cloneURL,
		"default_branch": "main",
		"private":        false,
	}
}

func (s *server) pullJSON(pr *PullRequest) map[string]any {
	labels := make([]map[string]any, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	return map[string]any{
		"number":           pr.Number,
		"state":            "open",
		"title":            pr.Title,
		"body":             "",
		"draft":            false,
		"mergeable":        true,
		"merge_commit_sha": pr.MergeSHA,
		"changed_files":    len(pr.Files),
		"labels":           labels,
		"user":             map[string]any{"login": "e2e-author"},
		"head":             map[string]any{"ref": pr.Branch, "sha": pr.HeadSHA, "repo": s.repoJSON()},
		"base":             map[string]any{"ref": pr.Base, "sha": pr.BaseSHA, "repo": s.repoJSON()},
	}
}

func (s *server) pull(r *http.Request) *PullRequest {
	if !s.ownRepo(r) {
		return nil
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prs[n]
}

func (s *server) getUser(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"login": s.user, "email": s.user + "@example.com"})
}

func (s *server) getRepo(w http.ResponseWriter, r *http.Request) {
	if !s.ownRepo(r) {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, s.repoJSON())
}

func (s *server) getPull(w http.ResponseWriter, r *http.Request) {
	pr := s.pull(r)
	if pr == nil {
		notFound(w)
		return
	}
	writeJSON(w, http.StatusOK, s.pullJSON(pr))
}

// listPulls lists every pull request, all open, on one page.
func (s *server) listPulls(w http.ResponseWriter, r *http.Request) {
	if !s.ownRepo(r) {
		notFound(w)
		return
	}
	s.mu.Lock()
	numbers := slices.Sorted(maps.Keys(s.prs))
	pulls := make([]map[string]any, 0, len(numbers))
	if page := r.URL.Query().Get("page"); page == "" || page == "1" {
		for _, n := range numbers {
			pulls = append(pulls, s.pullJSON(s.prs[n]))
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, pulls)
}

func (s *server) getPullFiles(w http.ResponseWriter, r *http.Request) {
	pr := s.pull(r)
	if pr == nil {
		notFound(w)
		return
	}
	files := make([]map[string]any, 0, len(pr.Files))
	// One page holds them all; a second page is empty.
	if page := r.URL.Query().Get("page"); page == "" || page == "1" {
		for _, f := range pr.Files {
			files = append(files, map[string]any{"filename": f, "status": "modified"})
		}
	}
	writeJSON(w, http.StatusOK, files)
}

// getZipball answers like GitHub: a redirect to a pre-signed download link
// on another host, which needs no token.
func (s *server) getZipball(w http.ResponseWriter, r *http.Request) {
	if !s.ownRepo(r) {
		notFound(w)
		return
	}
	sha := r.PathValue("sha")
	if validSHA(sha) != nil {
		notFound(w)
		return
	}
	if _, err := s.fixtures.lookup(sha); err != nil {
		notFound(w)
		return
	}
	host := cmp.Or(s.codeloadHost, r.Host)
	link := fmt.Sprintf("http://%s/_codeload/%s/%s/zip/%s?token=%s", host, s.owner, s.repo, sha, codeloadToken(sha))
	http.Redirect(w, r, link, http.StatusFound)
}

// codeloadToken is the signature in a download link.
func codeloadToken(sha string) string { return "signed-" + sha }

func (s *server) getCodeload(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	if !s.ownRepo(r) || validSHA(sha) != nil {
		notFound(w)
		return
	}
	if r.URL.Query().Get("token") != codeloadToken(sha) {
		http.Error(w, "bad or expired token", http.StatusForbidden)
		return
	}

	var delay time.Duration
	s.mu.Lock()
	for _, pr := range s.prs {
		if pr.MergeSHA == sha {
			delay = time.Duration(pr.ArchiveDelay)
		}
	}
	s.mu.Unlock()
	if delay > 0 {
		log.Printf("holding zipball %s for %s", sha, delay)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			log.Printf("zipball %s: client went away", sha)
			return
		}
	}

	if _, err := s.fixtures.lookup(sha); err != nil {
		notFound(w)
		return
	}
	zip, err := s.fixtures.zipball(r.Context(), s.owner+"-"+s.repo, sha)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	_, _ = w.Write(zip)
}

func (s *server) emptyList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

func (s *server) created(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusCreated, map[string]any{"id": 1})
}

func (s *server) commentJSON(c *Comment) map[string]any {
	return map[string]any{
		"id":      c.ID,
		"node_id": c.NodeID,
		"body":    c.Body,
		"user":    map[string]any{"login": s.user},
		// kubechecks links its commit status to this
		"html_url": fmt.Sprintf("https://github.example/%s/%s/pull/%d#issuecomment-%d", s.owner, s.repo, c.Issue, c.ID),
	}
}

func (s *server) listComments(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || !s.ownRepo(r) {
		notFound(w)
		return
	}
	out := []map[string]any{}
	if page := r.URL.Query().Get("page"); page == "" || page == "1" {
		s.mu.Lock()
		for _, c := range s.comments {
			if c.Issue == n && !c.Deleted {
				out = append(out, s.commentJSON(c))
			}
		}
		s.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, out)
}

type commentRequest struct {
	Body string `json:"body"`
}

func (s *server) createComment(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || !s.ownRepo(r) {
		notFound(w)
		return
	}
	var req commentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.nextID++
	seq := s.next()
	c := &Comment{ID: s.nextID, NodeID: fmt.Sprintf("IC_%d", s.nextID), Issue: n, Seq: seq, Updated: seq, Body: req.Body, History: []string{req.Body}}
	s.comments = append(s.comments, c)
	resp := s.commentJSON(c)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, resp)
}

func (s *server) comment(r *http.Request) *Comment {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || !s.ownRepo(r) {
		return nil
	}
	for _, c := range s.comments {
		if c.ID == id && !c.Deleted {
			return c
		}
	}
	return nil
}

func (s *server) updateComment(w http.ResponseWriter, r *http.Request) {
	var req commentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.comment(r)
	if c == nil {
		notFound(w)
		return
	}
	c.Body = req.Body
	c.History = append(c.History, req.Body)
	c.Updated = s.next()
	writeJSON(w, http.StatusOK, s.commentJSON(c))
}

func (s *server) deleteComment(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.comment(r)
	if c == nil {
		notFound(w)
		return
	}
	c.Deleted = true
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) createStatus(w http.ResponseWriter, r *http.Request) {
	if !s.ownRepo(r) {
		notFound(w)
		return
	}
	var req struct {
		State       string `json:"state"`
		Description string `json:"description"`
		Context     string `json:"context"`
		TargetURL   string `json:"target_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch req.State {
	case "error", "failure", "pending", "success":
	default:
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "invalid state " + req.State})
		return
	}
	s.mu.Lock()
	st := Status{Seq: s.next(), Time: time.Now(), SHA: r.PathValue("sha"), State: req.State, Description: req.Description, Context: req.Context, TargetURL: req.TargetURL}
	s.statuses = append(s.statuses, st)
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"id": st.Seq, "state": st.State, "context": st.Context})
}

// listStatuses lists a commit's statuses newest first, on one page, as
// GitHub does.
func (s *server) listStatuses(w http.ResponseWriter, r *http.Request) {
	if !s.ownRepo(r) {
		notFound(w)
		return
	}
	statuses := []map[string]any{}
	s.mu.Lock()
	if page := r.URL.Query().Get("page"); page == "" || page == "1" {
		for _, st := range slices.Backward(s.statuses) {
			if st.SHA == r.PathValue("sha") {
				statuses = append(statuses, map[string]any{"id": st.Seq, "state": st.State, "context": st.Context,
					"description": st.Description, "updated_at": st.Time.UTC().Format(time.RFC3339)})
			}
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, statuses)
}

// graphql answers the two operations kubechecks sends when it hides its old
// comments: a lookup of which are minimized, and minimizeComment.
func (s *server) graphql(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	byNode := map[string]*Comment{}
	for _, c := range s.comments {
		byNode[c.NodeID] = c
	}

	if input, ok := req.Variables["input"].(map[string]any); ok {
		id, _ := input["subjectId"].(string)
		c := byNode[id]
		if c == nil {
			writeJSON(w, http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": "no node " + id}}})
			return
		}
		c.Minimized = true
		c.Updated = s.next()
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"minimizeComment": map[string]any{
			"minimizedComment": map[string]any{"isMinimized": true, "minimizedReason": "outdated", "viewerCanMinimize": true},
		}}})
		return
	}

	ids, _ := req.Variables["ids"].([]any)
	nodes := make([]any, 0, len(ids))
	for _, v := range ids {
		id, _ := v.(string)
		if c := byNode[id]; c != nil {
			nodes = append(nodes, map[string]any{"id": c.NodeID, "isMinimized": c.Minimized})
		} else {
			nodes = append(nodes, nil)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"nodes": nodes}})
}

// openPullRequest is the body of POST /_e2e/prs.
type openPullRequest struct {
	Number       int               `json:"number"`
	Title        string            `json:"title"`
	Base         string            `json:"base"` // default main
	Branch       string            `json:"branch"`
	Files        map[string]string `json:"files"`
	Delete       []string          `json:"delete"`
	Labels       []string          `json:"labels"`
	ArchiveDelay Duration          `json:"archive_delay"`
}

// openPull commits the given changes on a branch off the base branch, creates the merge
// commit and returns the pull request as GitHub's API would, for a test to
// wrap in a webhook.
func (s *server) openPull(w http.ResponseWriter, r *http.Request) {
	var req openPullRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Number <= 0 || (len(req.Files) == 0 && len(req.Delete) == 0) {
		http.Error(w, "number and at least one file change are required", http.StatusBadRequest)
		return
	}
	pr, err := s.newPull(r.Context(), req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	s.prs[pr.Number] = pr
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"pull_request": s.pullJSON(pr), "repository": s.repoJSON()})
}

func (s *server) newPull(ctx context.Context, req openPullRequest) (*PullRequest, error) {
	// Git refs are named from the fake's own counter, so nothing the request
	// sends becomes part of a git argument.
	ref := s.fixtures.nextPull()
	req.Branch = fmt.Sprintf("e2e/pr-%d", ref)
	if req.Base == "" {
		req.Base = "main"
	}
	files := make(map[string][]byte, len(req.Files))
	for p, c := range req.Files {
		files[p] = []byte(c)
	}

	base, err := s.fixtures.lookup(req.Base)
	if err != nil {
		return nil, err
	}
	head, err := s.fixtures.commit(ctx, base, req.Branch, req.Title, files, req.Delete)
	if err != nil {
		return nil, err
	}
	merge, err := s.fixtures.merge(ctx, ref, req.Number, base, head)
	if err != nil {
		return nil, err
	}
	changed, err := s.fixtures.changedFiles(ctx, base, head)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		Number: req.Number, Title: req.Title, Base: req.Base, Branch: req.Branch,
		BaseSHA: base, HeadSHA: head, MergeSHA: merge, Files: changed,
		Labels: req.Labels, ArchiveDelay: req.ArchiveDelay,
	}, nil
}

func (s *server) getState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := State{Seq: s.seq, Calls: slices.Clone(s.calls), Statuses: slices.Clone(s.statuses)}
	for _, c := range s.comments {
		cc := *c
		cc.History = slices.Clone(c.History)
		st.Comments = append(st.Comments, cc)
	}
	writeJSON(w, http.StatusOK, st)
}
