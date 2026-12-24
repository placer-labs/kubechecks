package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gogit "github.com/go-git/go-git/v5"
	gogitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"golang.org/x/sync/singleflight"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
)

var tracer = otel.Tracer("pkg/git")

// RepoManager is the interface that both implementations satisfy
type RepoManager interface {
	// Clone returns a checkout of the repo at branchName. Hand it back with
	// Release once done, unless it is kept for the life of the process.
	Clone(ctx context.Context, cloneUrl, branchName string) (*Repo, error)
	// Release hands back a repo returned by Clone.
	Release(ctx context.Context, repo *Repo)
	// Update refreshes a repo returned by Clone to the latest of its branch.
	Update(ctx context.Context, repo *Repo) error
	Shutdown()
}

// PersistentRepoManager keeps one object store per repository URL, so a
// repository is downloaded once and later clones only fetch what changed.
// Every Clone gets its own working copy, pinned to the commit the revision
// resolved to, which borrows the cached objects through git alternates. The
// copy does not change until it is released, whatever other callers clone.
type PersistentRepoManager struct {
	lock          sync.RWMutex
	repos         map[string]*PersistentRepo
	persistentDir string
	cfg           config.ServerConfig
	done          chan struct{}
	shutdownOnce  sync.Once

	// Prevents thundering herd - ensures only one clone per repo happens
	cloneGroup singleflight.Group
	// beforeCacheClone, when set, runs inside the shared clone. Tests use it.
	beforeCacheClone func(ctx context.Context)
}

// cacheCloneTimeout bounds the shared clone of a repository into the cache.
// It runs detached from the context of whichever caller started it, since
// others may be waiting on it.
var cacheCloneTimeout = 15 * time.Minute

// checkoutsDirName is the subdirectory of the cache directory that holds the
// working copies handed out by Clone.
const checkoutsDirName = "checkouts"

// PersistentRepo is a repository's cached object store. Repo.Directory is the
// cache's location; its working copy is never checked out.
type PersistentRepo struct {
	*Repo

	// sem serializes fetches into the object store.
	sem chan struct{}
	// lastUsed is when the repo was last handed out or released, in unix nanoseconds.
	lastUsed atomic.Int64
	// refCount is the number of Clone results not yet released. Cleanup
	// leaves a repo alone while it is above zero, since their working copies
	// read its objects.
	refCount atomic.Int32
}

func newPersistentRepo(repo *Repo) *PersistentRepo {
	pr := &PersistentRepo{Repo: repo, sem: make(chan struct{}, 1)}
	pr.touch()
	return pr
}

func (pr *PersistentRepo) touch() { pr.lastUsed.Store(time.Now().UnixNano()) }

func (pr *PersistentRepo) idleFor(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, pr.lastUsed.Load()))
}

// lockFetch waits for the object store, or for ctx to end.
func (pr *PersistentRepo) lockFetch(ctx context.Context) error {
	select {
	case pr.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (pr *PersistentRepo) unlockFetch() { <-pr.sem }

// EphemeralRepoManager is the legacy implementation (per-request repos)
type EphemeralRepoManager struct {
	lock  sync.Mutex
	repos []*Repo
	cfg   config.ServerConfig
}

// NewRepoManager creates a new repository manager based on configuration
// If RepoCacheEnabled is true, returns PersistentRepoManager
// Otherwise returns EphemeralRepoManager for backward compatibility
func NewRepoManager(cfg config.ServerConfig) (RepoManager, error) {
	if cfg.RepoCacheEnabled {
		return NewPersistentRepoManager(cfg, cfg.RepoCacheDir)
	}
	return NewEphemeralRepoManager(cfg), nil
}

// NewPersistentRepoManager creates a persistent repository cache manager
func NewPersistentRepoManager(cfg config.ServerConfig, persistentDir string) (*PersistentRepoManager, error) {
	rm := &PersistentRepoManager{
		repos:         make(map[string]*PersistentRepo),
		persistentDir: persistentDir,
		cfg:           cfg,
		done:          make(chan struct{}),
	}

	// Create persistent directory if it doesn't exist
	if err := os.MkdirAll(persistentDir, 0o700); err != nil {
		return nil, errors.Wrapf(err, "failed to create persistent repo directory %s", persistentDir)
	}
	rm.removeLeftovers()

	log.Info().
		Str("dir", persistentDir).
		Str("ttl", cfg.RepoCacheTTL.String()).
		Msg("persistent repo cache enabled")

	// Start background cleanup goroutine
	go rm.startCleanupRoutine()

	// Start metrics update routine
	go rm.startMetricsUpdateRoutine()

	return rm, nil
}

// removeLeftovers deletes what an earlier process left in the cache
// directory: cached repositories, which this process does not track, working
// copies and unfinished clones. Only names this manager creates are touched,
// since the directory is configurable.
func (rm *PersistentRepoManager) removeLeftovers() {
	entries, err := os.ReadDir(rm.persistentDir)
	if err != nil {
		log.Warn().Err(err).Str("dir", rm.persistentDir).Msg("failed to list the repo cache directory")
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		owned := name == checkoutsDirName || strings.HasPrefix(name, cacheTempPrefix) || isRepoDirName(name)
		if !entry.IsDir() || !owned {
			continue
		}
		path := filepath.Join(rm.persistentDir, name)
		if err := os.RemoveAll(path); err != nil {
			log.Warn().Err(err).Str("dir", path).Msg("failed to remove a repo left by an earlier run")
			continue
		}
		log.Info().Str("dir", path).Msg("removed a repo left by an earlier run")
	}
}

// cacheTempPrefix names the directories repositories are cloned into before
// they are moved into place.
const cacheTempPrefix = "clone-"

// isRepoDirName reports whether name is one sanitizeRepoName produces.
func isRepoDirName(name string) bool {
	if len(name) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// NewEphemeralRepoManager creates a legacy ephemeral repository manager
func NewEphemeralRepoManager(cfg config.ServerConfig) *EphemeralRepoManager {
	return &EphemeralRepoManager{
		cfg: cfg,
	}
}

// Clone fetches branchName (a branch, tag or commit hash) into the cached
// object store and returns a working copy of it for the caller alone.
func (rm *PersistentRepoManager) Clone(ctx context.Context, cloneUrl, branchName string) (*Repo, error) {
	ctx, span := tracer.Start(ctx, "PersistentRepoManager.Clone")
	defer span.End()

	if branchName == "" {
		branchName = "HEAD"
	}

	pr, err := rm.acquireRepo(ctx, cloneUrl)
	if err != nil {
		return nil, err
	}

	repo, err := rm.checkoutForCheck(ctx, pr, branchName)
	if err != nil {
		pr.touch()
		pr.refCount.Add(-1)
		return nil, err
	}

	log.Info().
		Str("url", cloneUrl).
		Str("revision", branchName).
		Str("path", repo.Directory).
		Msg("checked out repository from the cache")

	return repo, nil
}

// acquireRepo returns the cached repo, cloning it first if needed, with a
// reference taken so cleanup leaves it alone until it is released.
func (rm *PersistentRepoManager) acquireRepo(ctx context.Context, cloneURL string) (*PersistentRepo, error) {
	key := generateRepoKey(cloneURL)
	// cleanup can remove the repo between cloning and taking the reference,
	// in which case it is cloned again
	for range 2 {
		if _, err := rm.GetOrCloneRepo(ctx, cloneURL); err != nil {
			return nil, err
		}

		// cleanupStaleRepos checks refCount under the write lock, so taking
		// the reference under the read lock cannot race with it
		rm.lock.RLock()
		pr, ok := rm.repos[key]
		if ok {
			pr.refCount.Add(1)
			pr.touch()
		}
		rm.lock.RUnlock()
		if ok {
			return pr, nil
		}
	}
	return nil, fmt.Errorf("repository %s was removed from the cache while cloning", cloneURL)
}

// checkoutSource is what a working copy is built from: the commit, and the
// cache's references it carries over.
type checkoutSource struct {
	commit plumbing.Hash
	// branch is the local branch to check out, empty for a detached HEAD
	// (tags and commit hashes).
	branch string
	refs   []*plumbing.Reference
}

// checkoutForCheck fetches revision into the cache and builds the caller's
// working copy of it.
func (rm *PersistentRepoManager) checkoutForCheck(ctx context.Context, pr *PersistentRepo, revision string) (*Repo, error) {
	src, err := rm.fetchIntoCache(ctx, pr, revision)
	if err != nil {
		return nil, err
	}
	dir, err := rm.newCheckout(pr, src)
	if err != nil {
		return nil, err
	}
	return &Repo{
		BranchName:     revision,
		Config:         pr.Config,
		CloneURL:       pr.CloneURL,
		Directory:      dir,
		BaseBranchName: revision,
	}, nil
}

// fetchIntoCache brings revision up to date in the cached object store and
// resolves it, holding the store's fetch lock.
func (rm *PersistentRepoManager) fetchIntoCache(ctx context.Context, pr *PersistentRepo, revision string) (checkoutSource, error) {
	ctx, span := tracer.Start(ctx, "fetchIntoCache")
	defer span.End()

	if err := pr.lockFetch(ctx); err != nil {
		return checkoutSource{}, err
	}
	defer pr.unlockFetch()

	repo, err := openRepo(pr.Directory)
	if err != nil {
		return checkoutSource{}, fmt.Errorf("failed to open cached repository: %w", err)
	}
	auth, err := pr.getAuth(ctx)
	if err != nil {
		return checkoutSource{}, fmt.Errorf("failed to get git credentials: %w", err)
	}

	if revision == "HEAD" {
		// the default branch can change, so ask the remote each time
		if err := pr.setupRemoteHead(ctx, repo); err != nil {
			return checkoutSource{}, fmt.Errorf("failed to resolve the default branch: %w", err)
		}
	}
	var src checkoutSource
	// origin/HEAD, and the branch it names, let GetRemoteHead answer without
	// asking the remote.
	head, headErr := repo.Reference(plumbing.NewRemoteHEADReferenceName("origin"), false)
	if headErr == nil && head.Type() == plumbing.SymbolicReference {
		src.refs = append(src.refs, head)
	}

	name := revision
	if revision == "HEAD" {
		if headErr != nil || head.Type() != plumbing.SymbolicReference {
			return checkoutSource{}, fmt.Errorf("the cached repository has no origin/HEAD: %w", plumbing.ErrReferenceNotFound)
		}
		name = strings.TrimPrefix(head.Target().String(), "refs/remotes/origin/")
	}

	repoFetchTotal.Inc()
	timer := prometheus.NewTimer(repoFetchDuration)
	rev, err := fetchRevision(ctx, repo, auth, name)
	timer.ObserveDuration()
	if err != nil {
		repoFetchFailed.Inc()
		return checkoutSource{}, err
	}
	repoFetchSuccess.Inc()
	src.commit = rev.hash
	src.branch = rev.branch

	targets := []plumbing.ReferenceName{}
	if rev.branch != "" {
		targets = append(targets, plumbing.NewRemoteReferenceName("origin", rev.branch))
	}
	if len(src.refs) > 0 {
		targets = append(targets, src.refs[0].Target())
	}
	for _, name := range targets {
		if ref, err := repo.Reference(name, false); err == nil && ref.Type() == plumbing.HashReference {
			src.refs = append(src.refs, ref)
		}
	}
	return src, nil
}

// newCheckout creates a working copy of src under the checkouts directory. It
// has no objects of its own: it reads the cache's through git alternates, and
// keeps the real remote as origin, so Update and GetRemoteHead work on it.
func (rm *PersistentRepoManager) newCheckout(pr *PersistentRepo, src checkoutSource) (dir string, err error) {
	root := filepath.Join(rm.persistentDir, checkoutsDirName)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("failed to create %s: %w", root, err)
	}
	dir, err = os.MkdirTemp(root, "checkout-")
	if err != nil {
		return "", fmt.Errorf("failed to create a working copy directory: %w", err)
	}
	defer func() {
		if err != nil {
			pkg.WipeDir(dir)
		}
	}()

	init, err := gogit.PlainInit(dir, false)
	if err != nil {
		return "", fmt.Errorf("failed to initialize the working copy: %w", err)
	}
	if _, err := init.CreateRemote(&gogitconfig.RemoteConfig{
		Name:  "origin",
		URLs:  []string{pr.CloneURL},
		Fetch: []gogitconfig.RefSpec{"+refs/heads/*:refs/remotes/origin/*"},
	}); err != nil {
		return "", fmt.Errorf("failed to add origin: %w", err)
	}
	if err := init.Storer.AddAlternate(filepath.Join(pr.Directory, gogit.GitDirName)); err != nil {
		return "", fmt.Errorf("failed to link the cached objects: %w", err)
	}

	repo, err := openRepo(dir)
	if err != nil {
		return "", fmt.Errorf("failed to open the working copy: %w", err)
	}
	for _, ref := range src.refs {
		if err := repo.Storer.SetReference(ref); err != nil {
			return "", fmt.Errorf("failed to copy %s: %w", ref.Name(), err)
		}
	}
	head := plumbing.NewHashReference(plumbing.HEAD, src.commit)
	if src.branch != "" {
		branch := plumbing.NewBranchReferenceName(src.branch)
		if err := repo.Storer.SetReference(plumbing.NewHashReference(branch, src.commit)); err != nil {
			return "", fmt.Errorf("failed to create branch %s: %w", src.branch, err)
		}
		head = plumbing.NewSymbolicReference(plumbing.HEAD, branch)
	}
	if err := repo.Storer.SetReference(head); err != nil {
		return "", fmt.Errorf("failed to set HEAD: %w", err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to get the worktree: %w", err)
	}
	if err := worktree.Reset(&gogit.ResetOptions{Commit: src.commit, Mode: gogit.HardReset}); err != nil {
		return "", fmt.Errorf("failed to check out %s: %w", src.commit, err)
	}
	return dir, nil
}

// GetOrCloneRepo returns the cached repo, cloning it into the cache first if
// needed. Concurrent callers share one clone, which is detached from their
// contexts (bounded by cacheCloneTimeout) so one caller giving up does not
// fail the others; each caller still stops waiting when its own context ends.
func (rm *PersistentRepoManager) GetOrCloneRepo(ctx context.Context, cloneURL string) (*PersistentRepo, error) {
	ctx, span := tracer.Start(ctx, "GetOrCloneRepo")
	defer span.End()

	repoKey := generateRepoKey(cloneURL)

	rm.lock.RLock()
	pr, exists := rm.repos[repoKey]
	rm.lock.RUnlock()
	if exists {
		repoCacheHits.Inc()
		return pr, nil
	}

	ch := rm.cloneGroup.DoChan(repoKey, func() (any, error) {
		cloneCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheCloneTimeout)
		defer cancel()
		return rm.cloneIntoCache(cloneCtx, repoKey, cloneURL)
	})
	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*PersistentRepo), nil
	case <-ctx.Done():
		return nil, fmt.Errorf("stopped waiting for the clone of %s: %w", cloneURL, ctx.Err())
	}
}

// cloneIntoCache clones cloneURL's branches into the cache, without a
// working copy, unless another caller already has.
func (rm *PersistentRepoManager) cloneIntoCache(ctx context.Context, repoKey, cloneURL string) (*PersistentRepo, error) {
	rm.lock.RLock()
	pr, exists := rm.repos[repoKey]
	rm.lock.RUnlock()
	if exists {
		repoCacheHits.Inc()
		return pr, nil
	}
	if rm.beforeCacheClone != nil {
		rm.beforeCacheClone(ctx)
	}

	repoCacheMisses.Inc()
	repoCloneTotal.Inc()
	log.Info().Str("url", cloneURL).Msg("cloning repository to persistent cache")
	timer := prometheus.NewTimer(repoCloneDuration)
	defer timer.ObserveDuration()

	tempDir, err := os.MkdirTemp(rm.persistentDir, cacheTempPrefix)
	if err != nil {
		repoCloneFailed.Inc()
		return nil, fmt.Errorf("failed to create a clone directory: %w", err)
	}
	repo := New(rm.cfg, cloneURL, "")
	repo.Directory = tempDir
	if err := repo.initCache(ctx); err != nil {
		repoCloneFailed.Inc()
		pkg.WipeDir(tempDir)
		return nil, fmt.Errorf("failed to clone repository to persistent cache: %w", err)
	}

	// A directory of the same name may be left from an earlier process or a
	// cleanup that could not remove it; this process does not track it.
	repoDir := filepath.Join(rm.persistentDir, sanitizeRepoName(cloneURL))
	if err := os.RemoveAll(repoDir); err != nil {
		repoCloneFailed.Inc()
		pkg.WipeDir(tempDir)
		return nil, fmt.Errorf("failed to clear %s: %w", repoDir, err)
	}
	if err := os.Rename(tempDir, repoDir); err != nil {
		repoCloneFailed.Inc()
		pkg.WipeDir(tempDir)
		return nil, fmt.Errorf("failed to move repository from %s to %s: %w", tempDir, repoDir, err)
	}
	repo.Directory = repoDir
	repoCloneSuccess.Inc()

	pr = newPersistentRepo(repo)
	rm.lock.Lock()
	rm.repos[repoKey] = pr
	rm.lock.Unlock()

	log.Info().Str("url", cloneURL).Str("path", repoDir).Msg("repository cloned to persistent cache")
	return pr, nil
}

// lookup returns the cached repo a Clone result belongs to.
func (rm *PersistentRepoManager) lookup(repo *Repo) *PersistentRepo {
	rm.lock.RLock()
	defer rm.lock.RUnlock()
	return rm.repos[generateRepoKey(repo.CloneURL)]
}

// Release deletes the caller's working copy and drops its reference, so the
// cached repo can expire once nothing uses it.
func (rm *PersistentRepoManager) Release(_ context.Context, repo *Repo) {
	if repo == nil {
		return
	}
	if rm.isCheckout(repo.Directory) {
		pkg.WipeDir(repo.Directory)
	}
	pr := rm.lookup(repo)
	if pr == nil {
		log.Warn().Str("url", repo.CloneURL).Msg("released a repository that is not in the cache")
		return
	}

	pr.touch()
	newCount := pr.refCount.Add(-1)

	log.Debug().
		Caller().
		Str("url", repo.CloneURL).
		Str("path", repo.Directory).
		Int32("ref_count", newCount).
		Msg("released repository")
}

// isCheckout reports whether dir is a working copy this manager handed out.
func (rm *PersistentRepoManager) isCheckout(dir string) bool {
	rel, err := filepath.Rel(filepath.Join(rm.persistentDir, checkoutsDirName), dir)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}

// Update refreshes the caller's working copy to the latest of its revision,
// and counts as a use so cleanup does not expire a repo that is refreshed but
// rarely checked.
func (rm *PersistentRepoManager) Update(ctx context.Context, repo *Repo) error {
	if pr := rm.lookup(repo); pr != nil {
		pr.touch()
	}
	return repo.Update(ctx)
}

// Clone implements RepoManager interface for EphemeralRepoManager
func (rm *EphemeralRepoManager) Clone(ctx context.Context, cloneUrl, branchName string) (*Repo, error) {
	repo := New(rm.cfg, cloneUrl, branchName)

	if err := repo.Clone(ctx); err != nil {
		return nil, errors.Wrap(err, "failed to clone repository")
	}

	rm.lock.Lock()
	defer rm.lock.Unlock()
	rm.repos = append(rm.repos, repo)

	return repo, nil
}

// Release removes the clone. Other clones, such as another check's or the
// policy and schema repos kept for the life of the process, are left alone.
func (rm *EphemeralRepoManager) Release(_ context.Context, repo *Repo) {
	rm.lock.Lock()
	i := slices.Index(rm.repos, repo)
	if i >= 0 {
		rm.repos = slices.Delete(rm.repos, i, i+1)
	}
	rm.lock.Unlock()

	if i >= 0 {
		repo.Wipe()
	}
}

// Update refreshes the clone in place.
func (rm *EphemeralRepoManager) Update(ctx context.Context, repo *Repo) error {
	return repo.Update(ctx)
}

// Shutdown stops the background routines for PersistentRepoManager. It is
// safe to call more than once.
func (rm *PersistentRepoManager) Shutdown() {
	rm.shutdownOnce.Do(func() {
		log.Info().Msg("shutting down persistent repo manager")
		close(rm.done)
	})
}

// Shutdown removes the clones still held, such as the policy and schema repos.
func (rm *EphemeralRepoManager) Shutdown() {
	rm.lock.Lock()
	repos := rm.repos
	rm.repos = nil
	rm.lock.Unlock()

	for _, repo := range repos {
		repo.Wipe()
	}
}

// startCleanupRoutine runs background cleanup for stale repos
// runs every 15m and trigger cleanupStaleRepos.
func (rm *PersistentRepoManager) startCleanupRoutine() {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			rm.cleanupStaleRepos()
		case <-rm.done:
			return
		}
	}
}

// cleanupStaleRepos removes repos that haven't been used recently
func (rm *PersistentRepoManager) cleanupStaleRepos() {
	log.Debug().Caller().Msg("starting cleanup of stale repositories")

	rm.lock.Lock()
	defer rm.lock.Unlock()

	now := time.Now()
	ttl := rm.cfg.RepoCacheTTL
	var removed int

	for key, pr := range rm.repos {
		// Skip if repo is currently in use
		if pr.refCount.Load() > 0 {
			continue
		}

		// Check if repo is stale
		if idle := pr.idleFor(now); idle > ttl {
			log.Info().
				Str("url", pr.CloneURL).
				Dur("unused_for", idle).
				Msg("removing stale repository from cache")

			pr.Wipe()
			delete(rm.repos, key)
			removed++
		}
	}

	if removed > 0 {
		log.Info().
			Int("removed", removed).
			Int("remaining", len(rm.repos)).
			Msg("cleanup completed")
	}
}

// Helper functions

// generateRepoKey creates a normalized cache key from clone URL
func generateRepoKey(cloneURL string) string {
	// Normalize URL (remove trailing .git, lowercase)
	normalized := strings.TrimSuffix(strings.ToLower(cloneURL), ".git")
	return normalized
}

// sanitizeRepoName creates a safe directory name from clone URL using SHA256 hash
func sanitizeRepoName(cloneURL string) string {
	// Use SHA256 hash for deterministic and collision-resistant directory names
	return fmt.Sprintf("%x", sha256.Sum256([]byte(cloneURL)))
}
