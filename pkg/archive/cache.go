package archive

import (
	"context"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
	"golang.org/x/sync/singleflight"

	"github.com/zapier/kubechecks/pkg/vcs"
)

// Cache manages a persistent cache of downloaded and extracted archives
type Cache struct {
	lock       sync.RWMutex
	entries    map[string]*CacheEntry
	baseDir    string
	ttl        time.Duration
	downloader *Downloader
	done       chan struct{}
	// retryDelay is the wait before the first retry of a failed download;
	// it doubles after each retry.
	retryDelay time.Duration

	// Prevents thundering herd - ensures only one download per archive happens
	downloadGroup singleflight.Group
}

// CacheEntry represents a cached archive
type CacheEntry struct {
	extractedPath string
	lastUsed      time.Time
	refCount      int32
}

// Config holds cache configuration
type Config struct {
	BaseDir string        // Base directory for cache (e.g., /tmp/kubechecks/archives)
	TTL     time.Duration // Time-to-live for cached archives
}

// NewCache creates a new archive cache
func NewCache(cfg Config) (*Cache, error) {
	if cfg.TTL == 0 {
		cfg.TTL = 1 * time.Hour // Default TTL
	}

	cache := &Cache{
		entries:    make(map[string]*CacheEntry),
		baseDir:    cfg.BaseDir,
		ttl:        cfg.TTL,
		downloader: NewDownloader(),
		done:       make(chan struct{}),
		retryDelay: 10 * time.Second,
	}

	// Create base directory
	if err := os.MkdirAll(cfg.BaseDir, 0o700); err != nil {
		return nil, errors.Wrapf(err, "failed to create archive cache directory %s", cfg.BaseDir)
	}
	cache.removeLeftovers()

	log.Info().
		Str("dir", cfg.BaseDir).
		Str("ttl", cfg.TTL.String()).
		Msg("archive cache enabled")

	// Start background cleanup routine
	go cache.startCleanupRoutine()

	// Start metrics update routine
	go cache.startMetricsUpdateRoutine()

	return cache, nil
}

// removeLeftovers deletes archives an earlier process extracted: this one
// does not track them, so they would never expire. Only directories named
// like a commit hash are touched, since the directory is configurable.
func (c *Cache) removeLeftovers() {
	entries, err := os.ReadDir(c.baseDir)
	if err != nil {
		log.Warn().Err(err).Str("dir", c.baseDir).Msg("failed to list the archive cache directory")
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isCommitHash(entry.Name()) {
			continue
		}
		path := filepath.Join(c.baseDir, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			log.Warn().Err(err).Str("dir", path).Msg("failed to remove an archive left by an earlier run")
		}
	}
}

// isCommitHash reports whether name is a full SHA-1 or SHA-256 commit hash.
func isCommitHash(name string) bool {
	if len(name) != 40 && len(name) != 64 {
		return false
	}
	_, err := hex.DecodeString(name)
	return err == nil
}

// GetOrDownload retrieves a cached archive or downloads it if not present.
// Returns the path to the extracted archive directory.
//
// Retry backoff runs outside the singleflight so callers with short-lived
// contexts are not blocked during sleep intervals. Each attempt is its own
// singleflight call — concurrent callers for the same SHA are still coalesced
// per attempt, they just don't wait through each other's backoff windows.
//
// Each attempt asks the VCS for a fresh download link, since a pre-signed
// link may have expired since the last one.
func (c *Cache) GetOrDownload(ctx context.Context, archive vcs.Archive) (string, error) {
	mergeCommitSHA := archive.SHA
	// Fast path: check cache before entering the retry loop.
	if path, ok := c.acquire(mergeCommitSHA); ok {
		archiveCacheHits.Inc()
		log.Debug().
			Caller().
			Str("merge_commit_sha", mergeCommitSHA).
			Str("path", path).
			Msg("using cached archive")
		return path, nil
	}

	archiveCacheMisses.Inc()
	log.Info().
		Str("merge_commit_sha", mergeCommitSHA).
		Msg("downloading archive to cache")

	// Using merge_commit_sha directly as it is globally unique.
	targetDir := filepath.Join(c.baseDir, mergeCommitSHA)

	const maxDownloadAttempts = 3
	retryDelay := c.retryDelay
	var lastErr error

	for attempt := range maxDownloadAttempts {
		if attempt > 0 {
			log.Info().
				Caller().
				Str("merge_commit_sha", mergeCommitSHA).
				Int("attempt", attempt+1).
				Int("max_attempts", maxDownloadAttempts).
				Dur("backoff", retryDelay).
				Err(lastErr).
				Msg("retrying archive download after transient failure")

			// Backoff outside singleflight — callers with expired contexts exit here
			// rather than waiting through the full retry window.
			select {
			case <-ctx.Done():
				return "", errors.Wrapf(ctx.Err(), "archive download retry interrupted after transient failure: %v", lastErr)
			case <-time.After(retryDelay):
				retryDelay *= 2
			}
		}

		start := time.Now()
		result, err, shared := c.downloadGroup.Do(mergeCommitSHA, func() (any, error) {
			// Re-check cache — another caller may have populated it while we waited.
			c.lock.RLock()
			entry, exists := c.entries[mergeCommitSHA]
			c.lock.RUnlock()
			if exists {
				archiveCacheHits.Inc()
				return entry.extractedPath, nil
			}

			// Remove any partial content left by a previous failed attempt.
			// os.RemoveAll is a no-op when targetDir does not exist yet.
			if removeErr := os.RemoveAll(targetDir); removeErr != nil {
				log.Warn().Err(removeErr).Str("dir", targetDir).Msg("failed to clean up partial archive directory before download")
			}

			link, err := archive.Link(ctx)
			if err != nil {
				return nil, errors.Wrap(err, "failed to get archive download link")
			}
			extractedPath, err := c.downloader.DownloadAndExtract(ctx, link.URL, targetDir, link.Headers)
			if err != nil {
				var httpErr *HTTPError
				if errors.As(err, &httpErr) && link.Signed &&
					(httpErr.StatusCode == http.StatusForbidden || httpErr.StatusCode == http.StatusNotFound) {
					err = &staleLinkError{err: err}
				}
				return nil, errors.Wrap(err, "failed to download and extract archive")
			}

			entry = &CacheEntry{
				extractedPath: extractedPath,
				lastUsed:      time.Now(),
			}
			c.lock.Lock()
			c.entries[mergeCommitSHA] = entry
			c.lock.Unlock()

			log.Info().
				Str("merge_commit_sha", mergeCommitSHA).
				Str("path", extractedPath).
				Msg("archive downloaded and cached")

			return extractedPath, nil
		})

		if shared {
			log.Info().
				Caller().
				Str("merge_commit_sha", mergeCommitSHA).
				Dur("waited", time.Since(start)).
				Bool("success", err == nil).
				Msg("singleflight coalesced: caller waited on an in-flight archive download")
		}

		if err == nil {
			if _, ok := c.acquire(mergeCommitSHA); ok {
				return result.(string), nil
			}
			err = errors.New("archive was evicted before it could be used")
		}

		lastErr = err

		if !isRetriableDownloadError(ctx, lastErr) {
			log.Debug().
				Caller().
				Err(lastErr).
				Msg("archive download error is not retriable")
			break
		}

		log.Warn().
			Caller().
			Err(lastErr).
			Int("attempt", attempt+1).
			Int("max_attempts", maxDownloadAttempts).
			Msg("transient archive download failure")
	}

	// Clean up any partial extraction left by the final failed attempt.
	if removeErr := os.RemoveAll(targetDir); removeErr != nil {
		log.Warn().Err(removeErr).Str("dir", targetDir).Msg("failed to clean up archive directory after failed download")
	}

	return "", errors.Wrap(lastErr, "failed to download and extract archive")
}

// acquire takes a reference on a cached archive under the write lock, so it
// cannot interleave with cleanupStaleArchives.
func (c *Cache) acquire(mergeCommitSHA string) (string, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	entry, exists := c.entries[mergeCommitSHA]
	if !exists {
		return "", false
	}
	entry.refCount++
	entry.lastUsed = time.Now()
	return entry.extractedPath, true
}

// Release decrements the reference count for an archive
func (c *Cache) Release(archiveURL, mergeCommitSHA string) {

	c.lock.Lock()
	entry, exists := c.entries[mergeCommitSHA]
	if !exists {
		c.lock.Unlock()
		return
	}
	if entry.refCount > 0 {
		entry.refCount--
	}
	entry.lastUsed = time.Now()
	newCount := entry.refCount
	c.lock.Unlock()

	log.Debug().
		Caller().
		Str("merge_commit_sha", mergeCommitSHA).
		Int32("ref_count", newCount).
		Msg("released archive reference")
}

// Shutdown stops the background cleanup routine
func (c *Cache) Shutdown() {
	log.Info().Msg("shutting down archive cache")
	close(c.done)
}

// startCleanupRoutine runs background cleanup for stale archives
func (c *Cache) startCleanupRoutine() {
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.cleanupStaleArchives()
		case <-c.done:
			return
		}
	}
}

// cleanupStaleArchives removes archives that haven't been used recently
func (c *Cache) cleanupStaleArchives() {
	log.Debug().Caller().Msg("starting cleanup of stale archives")

	c.lock.Lock()
	defer c.lock.Unlock()

	now := time.Now()
	var removed int

	for key, entry := range c.entries {
		// Skip if archive is currently in use
		if entry.refCount > 0 {
			continue
		}

		// Check if archive is stale
		if now.Sub(entry.lastUsed) > c.ttl {
			log.Info().
				Str("path", entry.extractedPath).
				Dur("unused_for", now.Sub(entry.lastUsed)).
				Msg("removing stale archive from cache")

			// Remove from disk
			if err := os.RemoveAll(entry.extractedPath); err != nil {
				log.Warn().Err(err).Str("path", entry.extractedPath).Msg("failed to remove archive directory")
			}

			delete(c.entries, key)
			removed++
		}
	}

	if removed > 0 {
		log.Info().
			Int("removed", removed).
			Int("remaining", len(c.entries)).
			Msg("cleanup completed")
	}
}

// startMetricsUpdateRoutine periodically updates cache metrics
func (c *Cache) startMetricsUpdateRoutine() {
	// Initial update
	c.updateCacheMetrics()

	// Update every 30 seconds
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			c.updateCacheMetrics()
		case <-c.done:
			return
		}
	}
}

// updateCacheMetrics updates cache size and count metrics
func (c *Cache) updateCacheMetrics() {
	c.lock.RLock()
	defer c.lock.RUnlock()

	// Update count
	archiveCacheCount.Set(float64(len(c.entries)))

	// Calculate total size
	var totalSize int64
	for _, entry := range c.entries {
		size, err := calculateDirSize(entry.extractedPath)
		if err != nil {
			log.Warn().Err(err).Str("dir", entry.extractedPath).Msg("failed to calculate archive size")
			continue
		}
		totalSize += size
	}

	archiveCacheSizeBytes.Set(float64(totalSize))
}

// Helper functions

// calculateDirSize calculates the total size of a directory in bytes
func calculateDirSize(path string) (int64, error) {
	var size int64
	err := filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size, err
}
