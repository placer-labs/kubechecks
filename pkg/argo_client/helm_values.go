package argo_client

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

// containsGlob reports whether the path includes glob meta-characters that
// filepath.Glob would expand (*, ?, or a character class).
func containsGlob(path string) bool {
	return strings.ContainsAny(path, "*?[")
}

// copyGlobValueFiles expands a glob-style Helm value file path (resolved
// relative to the app directory) and copies each matching file into the
// package at the same path. The original glob entry is left in
// source.Helm.ValueFiles so the Argo CD repo server can expand it once it
// receives the package.
//
// Absolute patterns are rejected; patterns leaving the repository, and
// matches that are symlinks to files outside it, fail through repoFiles.
func copyGlobValueFiles(files *repoFiles, destDir, appPath string, source v1alpha1.ApplicationSource, valueFile string) error {
	if filepath.IsAbs(valueFile) {
		return fmt.Errorf("absolute value file paths are not permitted: %q", valueFile)
	}

	pattern, err := repoPath(filepath.Join(appPath, valueFile))
	if err != nil {
		return err
	}
	matches, err := fs.Glob(files.FS(), filepath.ToSlash(pattern))
	if err != nil {
		return errors.Wrapf(err, "failed to expand glob %q", valueFile)
	}

	if len(matches) == 0 {
		if source.Helm != nil && source.Helm.IgnoreMissingValueFiles {
			log.Debug().Caller().
				Str("valueFile", valueFile).
				Msg("glob value file matched no files, skipping (IgnoreMissingValueFiles is true)")
			return nil
		}
		return fmt.Errorf("glob value file %q matched no files", valueFile)
	}

	for _, match := range matches {
		if err := files.copyFile(match, destDir); err != nil {
			if !ignoreValuesFileCopyError(source, match, err) {
				return errors.Wrapf(err, "failed to copy globbed value file %q", match)
			}
		}
	}
	return nil
}
