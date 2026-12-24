// Command fakegh is a stand-in for GitHub Enterprise in the kubechecks e2e
// suite (see e2e/). It serves:
//
//   - the slice of the REST API kubechecks calls, under /api/v3/, and GraphQL
//     at /api/graphql, recording every call;
//   - a git repository built from a fixtures directory over smart HTTP, at
//     /<owner>/<repo>.git, for Argo CD to sync from;
//   - test-only endpoints under /_e2e/: POST /_e2e/prs opens a pull request
//     (commits the change, builds the merge commit) and GET /_e2e/state
//     returns the recorded calls, commit statuses and comments.
//
// Zipballs, changed files and the git remote are all served from the same
// bare repository, so they cannot disagree.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	var (
		addr     = flag.String("addr", ":8080", "listen address")
		fixtures = flag.String("fixtures", "/fixtures", "directory holding the initial contents of the repository")
		dataDir  = flag.String("data", "/tmp/fakegh", "where to create the git repository")
		owner    = flag.String("owner", "e2e", "repository owner")
		repo     = flag.String("repo", "fixtures", "repository name")
		cloneURL = flag.String("clone-url", "http://fakegh.e2e.svc.cluster.local/e2e/fixtures.git", "clone URL reported for the repository")
		user     = flag.String("user", "kubechecks-e2e", "login reported for the API token's user")
		branches = flag.String("branches", "multi", "comma-separated branches to create alongside main, at the same commit")
		codeload = flag.String("codeload-host", "", "host the zipball endpoint redirects to, like codeload.github.com (default: the request's own host)")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	s, err := newServer(ctx, *fixtures, *dataDir, *owner, *repo, *cloneURL, *user, strings.Split(*branches, ",")...)
	if err != nil {
		log.Fatal(err)
	}
	s.codeloadHost = *codeload

	srv := &http.Server{Addr: *addr, Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("serving %s/%s on %s", *owner, *repo, *addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func newServer(ctx context.Context, fixtures, dataDir, owner, repo, cloneURL, user string, branches ...string) (*server, error) {
	gitRoot := filepath.Join(dataDir, "git")
	g, err := initRepo(ctx, filepath.Join(gitRoot, owner, repo+".git"), fixtures, branches...)
	if err != nil {
		return nil, err
	}
	return &server{
		owner: owner, repo: repo, cloneURL: cloneURL, user: user,
		fixtures: g, gitRoot: gitRoot,
		prs:    map[int]*PullRequest{},
		nextID: 1000,
	}, nil
}
