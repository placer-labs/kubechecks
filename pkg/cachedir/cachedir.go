// Package cachedir gives each process a directory of its own under a shared
// cache directory, and removes the directories of processes that are gone.
//
// A process holds an exclusive flock on a file in its directory for as long
// as it runs. The lock goes away with the process however it ends, so at
// start-up a directory whose lock can be taken belongs to nobody, and is
// removed; the directories of processes still running are left alone.
package cachedir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"
)

const (
	runPrefix   = "run-"
	claimPrefix = ".claim-"
	lockName    = ".lock"
)

// Dir is a directory owned by this process.
type Dir struct {
	Path string
	lock *os.File
}

// Claim creates a directory for this process under base, and removes the
// directories other processes left there. Entries of base for which legacy
// returns true, left by versions that kept their files directly in base, are
// removed too; legacy may be nil.
func Claim(base string, legacy func(name string) bool) (*Dir, error) {
	base, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create %s: %w", base, err)
	}
	removeLeftovers(base, legacy)

	// The directory is created, and locked, under a name removeLeftovers
	// ignores, then renamed: a process starting meanwhile must not see an
	// unlocked run directory and remove it.
	tmp, err := os.MkdirTemp(base, claimPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to create a directory in %s: %w", base, err)
	}
	lock, err := os.OpenFile(filepath.Join(tmp, lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err == nil {
		if err = tryLock(lock); err != nil {
			_ = lock.Close()
		}
	}
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, fmt.Errorf("failed to lock %s: %w", tmp, err)
	}
	path := filepath.Join(base, runPrefix+strings.TrimPrefix(filepath.Base(tmp), claimPrefix))
	if err := os.Rename(tmp, path); err != nil {
		_ = lock.Close()
		_ = os.RemoveAll(tmp)
		return nil, fmt.Errorf("failed to claim %s: %w", path, err)
	}
	return &Dir{Path: path, lock: lock}, nil
}

// Close drops the lock, leaving the directory for the next Claim to remove,
// as if the process had ended.
func (d *Dir) Close() { _ = d.lock.Close() }

// Release removes the directory and drops the lock.
func (d *Dir) Release() {
	if err := os.RemoveAll(d.Path); err != nil {
		log.Warn().Err(err).Str("dir", d.Path).Msg("failed to remove cache directory")
	}
	_ = d.lock.Close()
}

func removeLeftovers(base string, legacy func(string) bool) {
	entries, err := os.ReadDir(base)
	if err != nil {
		log.Warn().Err(err).Str("dir", base).Msg("failed to list cache directory")
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(base, name)
		switch {
		case !entry.IsDir():
			continue
		case strings.HasPrefix(name, runPrefix):
			if !ownerGone(path) {
				continue
			}
		case legacy != nil && legacy(name):
		default:
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			log.Warn().Err(err).Str("dir", path).Msg("failed to remove a cache directory left by an earlier run")
			continue
		}
		log.Info().Str("dir", path).Msg("removed a cache directory left by an earlier run")
	}
}

// ownerGone reports whether the process that claimed dir has ended. The lock
// taken to find out is dropped with the directory.
func ownerGone(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true // never got as far as locking
	}
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	return tryLock(f) == nil
}
