// Package worktree names the exact content of a git working tree, including
// uncommitted and untracked files, without touching the repository.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/planfmt"
	"github.com/ggstaxx/tools/internal/workspace"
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

func buildInput(name string) bool {
	if strings.Contains("/"+name, "/testdata/") {
		return true
	}
	switch path.Base(name) {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".go", ".c", ".h", ".s", ".cc", ".cpp", ".cxx", ".m", ".f", ".for", ".f90", ".syso", ".swig", ".swigcxx":
		return true
	}
	return false
}

// CheckIgnored rejects build inputs git add and ordinary status omit.
// Scan individual files, including those below ignored directories.
func CheckIgnored(ctx context.Context, root string, inputs ...string) error {
	return checkIgnored(ctx, root, nil, inputs)
}

// CheckOutputs rejects tool artifacts that would hide configured dependencies.
func CheckOutputs(cfg *config.Config, modPath string, outputs []string) error {
	for _, name := range outputs {
		if configuredInput(cfg, modPath, name) {
			return fmt.Errorf("tool output %q matches a configured input", name)
		}
	}
	return nil
}

func configuredInput(cfg *config.Config, modPath, name string) bool {
	_, matched := cfg.MatchAssetConsumers(name, modPath, nil)
	return matched || cfg.IsGlobalInvalidationFile(name)
}

// CheckPlanInputs includes dependencies invisible to both git and go list.
func CheckPlanInputs(ctx context.Context, root string, cfg *config.Config, modPath string, outputs []string, inputs ...string) error {
	if err := CheckOutputs(cfg, modPath, outputs); err != nil {
		return err
	}
	return checkIgnored(ctx, root, func(name string) bool { return configuredInput(cfg, modPath, name) }, inputs)
}

func checkIgnored(ctx context.Context, root string, configured func(string) bool, inputs []string) error {
	resolved := make(map[string]bool, len(inputs))
	for _, file := range inputs {
		resolved[file] = true
	}
	cmd := exec.CommandContext(ctx, "git", "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
	cmd.Dir = root
	data, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("check ignored inputs: %w", err)
	}
	var cache string
	cacheChecked := false
	for name := range strings.SplitSeq(string(data), "\x00") {
		if name == "" {
			continue
		}
		if configured != nil && configured(name) {
			return fmt.Errorf("ignored configured input %q", name)
		}
		if !resolved[name] {
			if !buildInput(name) {
				continue
			}
			if !cacheChecked {
				cacheChecked = true
				cmd := exec.CommandContext(ctx, "go", "env", "GOMODCACHE")
				cmd.Dir = root
				workspace.From(ctx).Configure(cmd)
				if out, err := cmd.Output(); err == nil {
					if real, err := CheckoutRoot(root); err == nil {
						cache = ResolvedRel(real, strings.TrimSpace(string(out)))
					}
				}
			}
			if cachedSource(root, cache, name) {
				continue
			}
		}

		return fmt.Errorf("dirty checkout: ignored build input %q", name)
	}
	return nil
}

// Only exempt read-only sources from a completed versioned module download.
// Explicitly linked inputs above always take precedence, including local
// replacements nested under the cache directory.
func cachedSource(root, cache, name string) bool {
	if cache == "" || cache == "." {
		return false
	}
	rel, ok := strings.CutPrefix(name, cache+"/")
	if !ok {
		return false
	}
	module, rest, ok := strings.Cut(rel, "@")
	version, _, file := strings.Cut(rest, "/")
	if !ok || !file || !strings.HasPrefix(version, "v") {
		return false
	}
	hash := filepath.Join(root, cache, "cache", "download", module, "@v", version+".ziphash")
	info, err := os.Lstat(filepath.Join(root, name))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 {
		return false
	}
	sum, err := os.ReadFile(hash)
	return err == nil && len(sum) == 47 && strings.HasPrefix(string(sum), "h1:")
}

// CheckArtifact permits only exact, untracked, non-input paths. Outputs may
// not exist yet. Never follow a symlink, including in a parent directory.
func CheckArtifact(ctx context.Context, root, name string) error {
	if name == "." || !fs.ValidPath(name) || !filepath.IsLocal(name) || strings.ContainsAny(name, "\\\x00") || buildInput(name) {
		return fmt.Errorf("invalid tool artifact %q", name)
	}
	current := root
	for component := range strings.SplitSeq(name, "/") {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		if current == filepath.Join(root, name) {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("not a regular tool file: %q", name)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("invalid tool directory: %q", current)
		}
	}
	for _, args := range [][]string{{"ls-files", "-z", "--"}, {"ls-tree", "-z", "HEAD", "--"}} {
		cmd := exec.CommandContext(ctx, "git", append(args, ":(literal)"+name)...)
		cmd.Dir = root
		data, err := cmd.Output()
		if err != nil {
			return err
		}
		if len(data) > 0 {
			return fmt.Errorf("tracked tool path %q", name)
		}
	}
	return nil
}

// CheckExclusion additionally verifies existing artifacts. A plan supplied
// by another process cannot establish file provenance by filename alone.
func CheckExclusion(ctx context.Context, root, name string) error {
	if err := CheckArtifact(ctx, root, name); err != nil {
		return err
	}
	full := filepath.Join(root, name)
	f, err := os.Open(full)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	const heading = "### Test Impact Plan ("
	var prefix [len(heading)]byte
	n, err := io.ReadFull(f, prefix[:])
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return err
	}
	if string(prefix[:n]) == heading {
		return nil
	}
	if n >= 2 && prefix[0] == 0x1f && prefix[1] == 0x8b {
		if _, err := indexfmt.ReadIndex(full); err == nil {
			return nil
		}
	} else if _, err := planfmt.ReadPlan(full); err == nil {
		return nil
	}
	return fmt.Errorf("unrecognized tool artifact %q", name)
}

// Take snapshots the working tree at repoRoot. Files ignored by git are left
// out, and exclude (repo-relative slash paths) keep their committed content.
func Take(ctx context.Context, repoRoot string, exclude []string) (*Snapshot, error) {
	if err := CheckIgnored(ctx, repoRoot); err != nil {
		return nil, err
	}
	for _, name := range exclude {
		if err := CheckExclusion(ctx, repoRoot, name); err != nil {
			return nil, err
		}
	}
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
