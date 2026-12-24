//go:build !unix

package cachedir

import "os"

// tryLock always succeeds where flock is not available, so leftovers are
// removed as if their processes were gone: do not share a cache directory
// between processes there.
func tryLock(*os.File) error { return nil }
