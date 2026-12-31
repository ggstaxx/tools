// Package worktree names the exact content of a git working tree, including
// uncommitted and untracked files, without touching the repository.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Snapshot is a git tree object holding the working tree's current content.
// Its objects live in a temporary object directory: run git with Env to read
// them, and call Close when done.
type Snapshot struct {
	Tree string
	Env  []string
	dir  string
}

// Close deletes the temporary index and objects.
func (s *Snapshot) Close() {
	if s != nil && s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// Take snapshots the working tree at repoRoot. Files ignored by git are left
// out, and exclude (repo-relative slash paths) keep their committed content.
func Take(ctx context.Context, repoRoot string, exclude []string) (*Snapshot, error) {
	indexPath, err := gitPath(ctx, repoRoot, "index")
	if err != nil {
		return nil, err
	}
	objects, err := gitPath(ctx, repoRoot, "objects")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "testtools-worktree-")
	if err != nil {
		return nil, err
	}
	s := &Snapshot{dir: dir}
	if err := s.write(ctx, repoRoot, indexPath, objects, exclude); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Snapshot) write(ctx context.Context, repoRoot, indexPath, objects string, exclude []string) error {
	tmpIndex := filepath.Join(s.dir, "index")
	tmpObjects := filepath.Join(s.dir, "objects")
	if err := os.Mkdir(tmpObjects, 0o700); err != nil {
		return err
	}
	// Start from the real index so git can skip rehashing unchanged files. Its
	// mtime comes along: git compares it with file mtimes to catch racy edits.
	if data, err := os.ReadFile(indexPath); err == nil {
		if err := os.WriteFile(tmpIndex, data, 0o600); err != nil {
			return err
		}
		if fi, err := os.Stat(indexPath); err == nil {
			if err := os.Chtimes(tmpIndex, fi.ModTime(), fi.ModTime()); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	alternates := objects
	if prev := os.Getenv("GIT_ALTERNATE_OBJECT_DIRECTORIES"); prev != "" {
		alternates += string(os.PathListSeparator) + prev
	}
	s.Env = append(os.Environ(),
		"GIT_INDEX_FILE="+tmpIndex,
		"GIT_OBJECT_DIRECTORY="+tmpObjects,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES="+alternates,
	)
	if _, err := s.git(ctx, repoRoot, "-c", "advice.addEmbeddedRepo=false", "add", "-A", "--", "."); err != nil {
		return err
	}
	// Undo excluded files afterwards: `git add` rejects an exclude pathspec
	// that names an ignored file.
	if len(exclude) > 0 {
		args := []string{"reset", "-q", "HEAD", "--"}
		for _, p := range exclude {
			args = append(args, ":(top,literal)"+p)
		}
		if _, err := s.git(ctx, repoRoot, args...); err != nil {
			return err
		}
	}
	tree, err := s.git(ctx, repoRoot, "write-tree")
	if err != nil {
		return err
	}
	s.Tree = tree
	return nil
}

func (s *Snapshot) git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = s.Env
	return run(cmd)
}

func gitPath(ctx context.Context, repoRoot, name string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-path", name)
	cmd.Dir = repoRoot
	p, err := run(cmd)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoRoot, p)
	}
	return p, nil
}

func run(cmd *exec.Cmd) (string, error) {
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(cmd.Args[1:], " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
