package pkg

import (
	"io/fs"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"
)

var (
	GitTag    = ""
	GitCommit = ""
)

func WipeDir(dir string) {
	log.Debug().Caller().Str("path", dir).Msg("wiping path")
	if err := os.RemoveAll(dir); err != nil {
		log.Error().
			Err(err).
			Str("path", dir).
			Msg("failed to wipe path")
	}
}

// WithErrorLogging returns a function that will execute the given function and log any errors that occur.
func WithErrorLogging(f func() error, msg string) {
	if err := f(); err != nil {
		log.Error().Err(err).Msg(msg)
	}
}

// MaxCommentsPerCheck is as far as a report can go: part numbers in the comment
// header are budgeted for three digits.
const MaxCommentsPerCheck = 999

// dirSize is the total size of the files under path, in bytes. Symlinks are
// not followed.
func dirSize(path string) (int64, error) {
	var size int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size += info.Size()
		return nil
	})
	return size, err
}

// TotalDirSize sums dirSize over dirs, for cache size metrics. A directory
// that can't be measured is logged and left out.
func TotalDirSize(dirs []string, what string) int64 {
	var total int64
	for _, dir := range dirs {
		size, err := dirSize(dir)
		if err != nil {
			log.Warn().Err(err).Str("dir", dir).Msgf("failed to calculate %s size", what)
			continue
		}
		total += size
	}
	return total
}
