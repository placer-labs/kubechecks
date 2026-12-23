package git

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"golang.org/x/sync/singleflight"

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

// PersistentRepoManager manages a persistent cache of git repositories
type PersistentRepoManager struct {
	lock          sync.RWMutex
	repos         map[string]*PersistentRepo
	persistentDir string
	cfg           config.ServerConfig
	done          chan struct{}
	shutdownOnce  sync.Once

	// Prevents thundering herd - ensures only one clone per repo happens
	cloneGroup singleflight.Group
}

// PersistentRepo wraps a Repo with metadata for caching
type PersistentRepo struct {
	*Repo
	baseBranch string

	// mu serializes git operations on the shared working copy.
	mu sync.Mutex
	// lastUsed is when the repo was last handed out or released, in unix nanoseconds.
	lastUsed atomic.Int64
	// refCount is the number of Clone results not yet released. Cleanup
	// leaves a repo alone while it is above zero.
	refCount atomic.Int32
}

func (pr *PersistentRepo) touch() { pr.lastUsed.Store(time.Now().UnixNano()) }

func (pr *PersistentRepo) idleFor(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, pr.lastUsed.Load()))
}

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

// NewEphemeralRepoManager creates a legacy ephemeral repository manager
func NewEphemeralRepoManager(cfg config.ServerConfig) *EphemeralRepoManager {
	return &EphemeralRepoManager{
		cfg: cfg,
	}
}

// Clone implements RepoManager interface for PersistentRepoManager
// Creates isolated temp branch for each PR check
func (rm *PersistentRepoManager) Clone(ctx context.Context, cloneUrl, branchName string) (*Repo, error) {
	ctx, span := tracer.Start(ctx, "PersistentRepoManager.Clone")
	defer span.End()

	pr, err := rm.acquireRepo(ctx, cloneUrl, branchName)
	if err != nil {
		return nil, err
	}

	repoCopy, err := rm.checkoutForCheck(ctx, pr, branchName)
	if err != nil {
		pr.touch()
		pr.refCount.Add(-1)
		return nil, err
	}

	log.Info().
		Str("url", cloneUrl).
		Str("temp_branch", repoCopy.TempBranch).
		Str("base_branch", branchName).
		Msg("created isolated temp branch for PR check")

	return repoCopy, nil
}

// acquireRepo returns the cached repo, cloning it first if needed, with a
// reference taken so cleanup leaves it alone until it is released.
func (rm *PersistentRepoManager) acquireRepo(ctx context.Context, cloneURL, baseBranch string) (*PersistentRepo, error) {
	key := generateRepoKey(cloneURL)
	// cleanup can remove the repo between cloning and taking the reference,
	// in which case it is cloned again
	for range 2 {
		if _, err := rm.GetOrCloneRepo(ctx, cloneURL, baseBranch); err != nil {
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
	return nil, errors.Errorf("repository %s was removed from the cache while cloning", cloneURL)
}

// checkoutForCheck brings the shared working copy to the latest of
// branchName, creates a temp branch there for one check, and returns the
// check's copy of the repo. The copy is made under pr.mu, since another
// check may switch pr to its own branch right after.
func (rm *PersistentRepoManager) checkoutForCheck(ctx context.Context, pr *PersistentRepo, branchName string) (*Repo, error) {
	pr.mu.Lock()
	defer pr.mu.Unlock()

	if err := rm.UpdateBaseBranch(ctx, pr, branchName); err != nil {
		return nil, errors.Wrap(err, "failed to update base branch")
	}

	prIdentifier := fmt.Sprintf("%d", time.Now().UnixNano())
	commitSHA, err := pr.GetCurrentCommitSHA()
	if err != nil {
		// If we can't get SHA, use a fallback
		commitSHA = "00000000"
	}

	tempBranch, err := pr.CreateTempBranch(ctx, prIdentifier, commitSHA)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create temp branch")
	}
	return &Repo{
		BranchName:     pr.BranchName,
		Config:         pr.Config,
		CloneURL:       pr.CloneURL,
		Directory:      pr.Directory,
		TempBranch:     tempBranch,
		BaseBranchName: branchName,
	}, nil
}

// GetOrCloneRepo retrieves a cached repo or clones it if not present
func (rm *PersistentRepoManager) GetOrCloneRepo(ctx context.Context, cloneURL, baseBranch string) (*PersistentRepo, error) {
	ctx, span := tracer.Start(ctx, "GetOrCloneRepo")
	defer span.End()

	repoKey := generateRepoKey(cloneURL)

	// Use singleflight to prevent duplicate clones for the same repo
	result, err, _ := rm.cloneGroup.Do(repoKey, func() (interface{}, error) {
		// Check if repo already exists in cache
		rm.lock.RLock()
		pr, exists := rm.repos[repoKey]
		rm.lock.RUnlock()

		if exists {
			// Cache hit - reuse existing repo
			repoCacheHits.Inc()
			log.Debug().
				Caller().
				Str("url", cloneURL).
				Str("branch", baseBranch).
				Msg("using cached repository")
			return pr, nil
		}

		// Cache miss - need to clone
		repoCacheMisses.Inc()
		repoCloneTotal.Inc()

		// Clone the repository to persistent storage
		log.Info().
			Str("url", cloneURL).
			Str("branch", baseBranch).
			Msg("cloning repository to persistent cache")

		repoDir := filepath.Join(rm.persistentDir, sanitizeRepoName(cloneURL))

		// Create the repo object
		repo := New(rm.cfg, cloneURL, baseBranch)

		// Record clone duration
		timer := prometheus.NewTimer(repoCloneDuration)
		defer timer.ObserveDuration()

		// First clone to temp, then move to persistent location
		// This avoids issues with execGitCommand trying to chdir to non-existent directory
		if err := repo.Clone(ctx); err != nil {
			repoCloneFailed.Inc()
			return nil, errors.Wrap(err, "failed to clone repository to persistent cache")
		}
		repoCloneSuccess.Inc()

		// Move from temp to persistent location
		tempDir := repo.Directory
		if err := os.Rename(tempDir, repoDir); err != nil {
			// If rename fails, try to remove temp and return error
			if removeErr := os.RemoveAll(tempDir); removeErr != nil {
				log.Warn().Err(removeErr).Str("dir", tempDir).Msg("failed to remove temp directory after rename failure")
			}
			return nil, errors.Wrapf(err, "failed to move repository from %s to %s", tempDir, repoDir)
		}
		repo.Directory = repoDir

		// Create persistent repo wrapper
		pr = &PersistentRepo{
			Repo:       repo,
			baseBranch: baseBranch,
		}
		pr.touch()

		// Add to cache
		rm.lock.Lock()
		rm.repos[repoKey] = pr
		rm.lock.Unlock()

		log.Info().
			Str("url", cloneURL).
			Str("path", repoDir).
			Msg("repository cloned to persistent cache")

		return pr, nil
	})

	if err != nil {
		return nil, err
	}

	return result.(*PersistentRepo), nil
}

// UpdateBaseBranch updates a cached repository's base branch to latest.
// The caller holds pr.mu.
func (rm *PersistentRepoManager) UpdateBaseBranch(ctx context.Context, pr *PersistentRepo, baseBranch string) error {
	ctx, span := tracer.Start(ctx, "UpdateBaseBranch")
	defer span.End()

	log.Debug().
		Caller().
		Str("url", pr.CloneURL).
		Str("branch", baseBranch).
		Str("path", pr.Directory).
		Msg("updating base branch in cached repository")

	// Switch to a different base branch (or HEAD). The branch may have no
	// local ref, so rather than checking one out, detach HEAD and let the
	// update below reset it to the fetched remote branch. Detaching first
	// keeps that reset from moving a local branch.
	if baseBranch != "" && pr.BranchName != baseBranch {
		log.Debug().
			Caller().
			Str("from", pr.BranchName).
			Str("to", baseBranch).
			Msg("switching base branch")

		if err := pr.detachHead(); err != nil {
			return errors.Wrapf(err, "failed to switch to branch %s", baseBranch)
		}
		pr.BranchName = baseBranch
	}

	// Pull latest changes
	if err := pr.Update(ctx); err != nil {
		return errors.Wrap(err, "failed to update base branch")
	}

	pr.baseBranch = baseBranch

	log.Debug().
		Caller().
		Str("url", pr.CloneURL).
		Str("branch", baseBranch).
		Msg("base branch updated successfully")

	return nil
}

// lookup returns the cached repo a Clone result belongs to.
func (rm *PersistentRepoManager) lookup(repo *Repo) *PersistentRepo {
	rm.lock.RLock()
	defer rm.lock.RUnlock()
	return rm.repos[generateRepoKey(repo.CloneURL)]
}

// Release removes the check's temp branch and drops its reference, so the
// repo can expire once nothing uses it.
func (rm *PersistentRepoManager) Release(ctx context.Context, repo *Repo) {
	if repo == nil {
		return
	}
	pr := rm.lookup(repo)
	if pr == nil {
		log.Warn().Str("url", repo.CloneURL).Msg("released a repository that is not in the cache")
		return
	}

	pr.mu.Lock()
	if err := pr.RemoveTempBranch(ctx, repo.TempBranch); err != nil {
		log.Warn().Err(err).Str("temp_branch", repo.TempBranch).Msg("failed to remove temp branch")
	}
	pr.mu.Unlock()

	pr.touch()
	newCount := pr.refCount.Add(-1)

	log.Debug().
		Caller().
		Str("url", repo.CloneURL).
		Str("temp_branch", repo.TempBranch).
		Int32("ref_count", newCount).
		Msg("released repository")
}

// Update refreshes repo under the lock checks use, and counts as a use so
// cleanup does not expire a repo that is refreshed but rarely checked.
func (rm *PersistentRepoManager) Update(ctx context.Context, repo *Repo) error {
	pr := rm.lookup(repo)
	if pr == nil {
		return repo.Update(ctx)
	}
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.touch()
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
