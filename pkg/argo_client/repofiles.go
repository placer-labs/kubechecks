package argo_client

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// repoFiles reads a repository checkout for packaging. Paths are relative to
// the repository root and may use "../" as long as they stay inside it, as
// Argo CD allows. Symlinks are followed, but only to targets inside the
// repository: reads go through an os.Root, which refuses the others.
type repoFiles struct {
	root *os.Root
	// kept maps the destinations of copyFileAs and copyDirAs to their sources
	kept map[string]string
}

func openRepoFiles(dir string) (*repoFiles, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to open repository: %w", err)
	}
	return &repoFiles{root: root, kept: make(map[string]string)}, nil
}

func (r *repoFiles) Close() error { return r.root.Close() }

// FS returns the repository as an fs.FS with the same confinement.
func (r *repoFiles) FS() fs.FS { return r.root.FS() }

// errOutsideRepo is returned for paths that leave the repository root.
var errOutsideRepo = errors.New("path leaves the repository")

// repoPath cleans p, relative to the repository root, and checks that it
// stays inside the repository. A leading "/" means the repository root.
func repoPath(p string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(p))
	if filepath.IsAbs(clean) {
		clean = filepath.Clean(clean[1:])
		if clean == "" {
			clean = "."
		}
	}
	if clean != "." && !filepath.IsLocal(clean) {
		return "", fmt.Errorf("%q: %w", p, errOutsideRepo)
	}
	return clean, nil
}

// errPackageConflict is returned when two different files would be packaged
// at the same path.
var errPackageConflict = errors.New("a different file is already packaged at this path")

// copyFile copies the file at rel into dstRoot at the same relative path,
// overwriting it.
func (r *repoFiles) copyFile(rel, dstRoot string) error {
	rel, err := repoPath(rel)
	if err != nil {
		return err
	}
	return r.copyFileTo(rel, filepath.Join(dstRoot, rel), false)
}

// copyFileAs copies the file at rel into dstRoot at the relative path as. If
// an earlier copyFileAs or copyDirAs put a different file there, the copy
// fails with errPackageConflict.
func (r *repoFiles) copyFileAs(rel, as, dstRoot string) error {
	rel, as, err := repoPaths(rel, as)
	if err != nil {
		return err
	}
	return r.copyFileTo(rel, filepath.Join(dstRoot, as), true)
}

// repoPaths cleans and checks a source path and the path it is copied to.
func repoPaths(rel, as string) (string, string, error) {
	rel, err := repoPath(rel)
	if err != nil {
		return "", "", err
	}
	as, err = repoPath(as)
	if err != nil {
		return "", "", err
	}
	return rel, as, nil
}

// copyFileTo copies the file at rel to dst. With keep, it records that dst
// holds rel, and a file another keep copy already put at dst is kept if it
// has the same content and is an errPackageConflict if not.
func (r *repoFiles) copyFileTo(rel, dst string, keep bool) (err error) {
	src, err := r.root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	if keep {
		if prev, ok := r.kept[dst]; ok {
			if prev == rel {
				return nil
			}
			existing, err := os.ReadFile(dst)
			if err != nil {
				return err
			}
			content, err := io.ReadAll(src)
			if err != nil {
				return err
			}
			if !bytes.Equal(content, existing) {
				return fmt.Errorf("%s and %s: %w", prev, rel, errPackageConflict)
			}
			return nil
		}
		r.kept[dst] = rel
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("failed to make directories: %w", err)
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	_, err = io.Copy(out, src)
	return err
}

// copyDir copies the directory at rel into dstRoot at the same relative path,
// overwriting files that are there already. Symlinks are replaced with what
// they point at, since a link pointing elsewhere in the repository would
// dangle in the package; a link back to a directory being copied is skipped.
func (r *repoFiles) copyDir(rel, dstRoot string) error {
	rel, err := repoPath(rel)
	if err != nil {
		return err
	}
	return r.copyDirTo(rel, filepath.Join(dstRoot, rel), false, nil)
}

// copyDirAs copies the directory at rel into dstRoot at the relative path as,
// with the same check as copyFileAs.
func (r *repoFiles) copyDirAs(rel, as, dstRoot string) error {
	rel, as, err := repoPaths(rel, as)
	if err != nil {
		return err
	}
	return r.copyDirTo(rel, filepath.Join(dstRoot, as), true, nil)
}

func (r *repoFiles) copyDirTo(rel, dst string, keep bool, parents []os.FileInfo) error {
	info, err := r.root.Stat(rel)
	if err != nil {
		return err
	}
	for _, parent := range parents {
		if os.SameFile(parent, info) {
			return nil
		}
	}
	parents = append(parents, info)

	if keep {
		// two different directories would be merged into one
		if prev, ok := r.kept[dst]; ok && prev != rel {
			prevInfo, err := r.root.Stat(prev)
			if err != nil {
				return err
			}
			if !os.SameFile(prevInfo, info) {
				return fmt.Errorf("%s and %s: %w", prev, rel, errPackageConflict)
			}
		}
		r.kept[dst] = rel
	}

	if err := os.MkdirAll(dst, 0o700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dst, err)
	}
	entries, err := fs.ReadDir(r.root.FS(), filepath.ToSlash(rel))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		childRel := filepath.Join(rel, entry.Name())
		childDst := filepath.Join(dst, entry.Name())
		// Stat follows symlinks, and fails for those leaving the repository.
		child, err := r.root.Stat(childRel)
		if err != nil {
			return fmt.Errorf("%s: %w", childRel, err)
		}
		if child.IsDir() {
			err = r.copyDirTo(childRel, childDst, keep, parents)
		} else {
			err = r.copyFileTo(childRel, childDst, keep)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
