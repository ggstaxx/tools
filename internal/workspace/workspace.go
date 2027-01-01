// Package workspace pins the Go command to a validated checkout. A nil
// Workspace means single-module mode, including for callers without a context.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	Single        = "single"
	Multi         = "workspace"
	Version       = 1
	SymbolVersion = 3
)

var ErrOff = errors.New("-workspace conflicts with GOWORK=off")

// Flag retains the distinction between an omitted flag and -workspace=false.
func Flag(f *flag.FlagSet, dst **bool) {
	f.BoolFunc("workspace", "use all members of the repository go.work", func(s string) error {
		v, err := strconv.ParseBool(s)
		*dst = &v
		return err
	})
}

type Module struct {
	ModulePath string `json:"module_path"`
	ModuleRel  string `json:"module_rel"`
}

type Workspace struct {
	Root        string
	WorkFileRel string
	Modules     []Module
	temp        string
	rebased     bool
}

type contextKey struct{}

func With(ctx context.Context, w *Workspace) context.Context {
	return context.WithValue(ctx, contextKey{}, w)
}

func From(ctx context.Context) *Workspace { w, _ := ctx.Value(contextKey{}).(*Workspace); return w }

func (w *Workspace) Scope() string {
	if w == nil {
		return Single
	}
	return Multi
}

func (w *Workspace) Matches(scope, file string, modules []Module) bool {
	if w == nil {
		return scope == Single && file == "" && len(modules) == 0
	}
	return scope == Multi && w.WorkFileRel == file && slices.Equal(w.Modules, modules)
}

// Key deliberately excludes checkout location and revision-varying metadata.
func (w *Workspace) Key() string {
	if w == nil {
		return ""
	}
	b, _ := json.Marshal([]any{Multi, Version, w.WorkFileRel, w.Modules})
	return fmt.Sprintf("workspace=%x", sha256.Sum256(b))
}

func portable(s string) bool {
	if !fs.ValidPath(s) || strings.ContainsAny(s, "\\:\x00\r\n<>\"|?*") {
		return false
	}
	_, err := filepath.Localize(s)
	return err == nil
}

func Validate(scope, file string, mods []Module, version, symbol int) error {
	if scope == Single && file == "" && len(mods) == 0 && version == 0 && symbol == 2 {
		return nil
	}
	if scope != Multi || version != Version || symbol != SymbolVersion || !portable(file) || path.Base(file) != "go.work" || len(mods) == 0 {
		return fmt.Errorf("invalid scope or workspace metadata for %q", scope)
	}
	dirs := map[string]bool{}
	last := ""
	for _, m := range mods {
		dir := strings.ToLower(m.ModuleRel)
		if !portable(m.ModuleRel) || dirs[dir] || !portable(m.ModulePath) || m.ModulePath == "." || m.ModulePath <= last || strings.ContainsAny(m.ModulePath, " ,@\t") || strings.HasPrefix(m.ModulePath, "-") || strings.Contains(m.ModulePath, "...") {
			return fmt.Errorf("invalid, duplicate or unsorted workspace module %q at %q", m.ModulePath, m.ModuleRel)
		}
		dirs[dir] = true
		last = m.ModulePath
	}
	return nil
}

func under(name, base string) bool { return name == base || strings.HasPrefix(name, base+"/") }
func (w *Workspace) ModuleForFile(file string) (best Module, ok bool) {
	if !portable(file) {
		return
	}
	for _, m := range w.Modules {
		if m.ModuleRel == "." || under(file, m.ModuleRel) {
			if !ok || best.ModuleRel == "." || len(m.ModuleRel) > len(best.ModuleRel) {
				best, ok = m, true
			}
		}
	}
	return
}

func (w *Workspace) ModuleForImport(pkg string) (best Module, ok bool) {
	for _, m := range w.Modules {
		if under(pkg, m.ModulePath) && len(m.ModulePath) > len(best.ModulePath) {
			best, ok = m, true
		}
	}
	return
}

func (w *Workspace) Import(dir string) string {
	m, ok := w.ModuleForFile(dir)
	if !ok {
		return ""
	}
	if dir == m.ModuleRel {
		return m.ModulePath
	}
	return path.Join(m.ModulePath, strings.TrimPrefix(dir, m.ModuleRel+"/"))
}

func (w *Workspace) Dir(pkg string) string {
	m, ok := w.ModuleForImport(pkg)
	if !ok {
		return ""
	}
	dir := path.Join(m.ModuleRel, strings.TrimPrefix(pkg, m.ModulePath))
	if w.Import(dir) != pkg {
		return ""
	}
	return dir
}

func (w *Workspace) CheckPackage(pkg, dir string) error {
	if w == nil {
		return nil
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	rel := w.Dir(pkg)
	if rel == "" || real != filepath.Join(w.Root, filepath.FromSlash(rel)) {
		return fmt.Errorf("package %s at %s does not match workspace", pkg, dir)
	}
	return nil
}

// Patterns lists directories relative to Root. Import wildcards can force
// version lookups and include unrelated dependencies sharing a path prefix.
func (w *Workspace) Patterns(patterns []string) []string {
	if w == nil {
		return patterns
	}
	var result []string
	for _, p := range patterns {
		if p == "..." {
			p = "./..."
		}
		prefix, recursive := strings.CutSuffix(p, "/...")
		if !recursive {
			result = append(result, p)
			continue
		}
		if !strings.HasPrefix(p, "./") {
			before := len(result)
			for _, m := range w.Modules {
				if under(m.ModulePath, prefix) {
					result = append(result, directoryPattern(m.ModuleRel))
				}
			}
			if dir := w.Dir(prefix); dir != "" {
				result = append(result, directoryPattern(dir))
			} else if len(result) == before {
				result = append(result, p)
			}
			continue
		}
		dir := path.Clean(prefix)
		before := len(result)
		for _, m := range w.Modules {
			if dir == "." || under(m.ModuleRel, dir) {
				result = append(result, directoryPattern(m.ModuleRel))
			}
		}
		if len(result) > before && (dir == "." || w.Import(dir) == "") {
			continue
		}
		result = append(result, p)
	}
	slices.Sort(result)
	return slices.Compact(result)
}

func directoryPattern(dir string) string {
	if dir == "." {
		return "./..."
	}
	return "./" + dir + "/..."
}

// CoverPatterns selects linked imports, including those in other members.
func (w *Workspace) CoverPatterns() []string {
	if w == nil {
		return []string{"./..."}
	}
	patterns := make([]string, len(w.Modules))
	for i, m := range w.Modules {
		patterns[i] = m.ModulePath + "/..."
	}
	slices.Sort(patterns)
	return patterns
}

func (w *Workspace) CoverPkg() string { return strings.Join(w.CoverPatterns(), ",") }

func SingleModeEnv() []string                  { return pinned(nil, "off") }
func WorkspaceEnv(workFileAbs string) []string { return pinned(nil, workFileAbs) }
func pinned(env []string, file string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+1)
	for _, v := range env {
		k, _, _ := strings.Cut(v, "=")
		if !strings.EqualFold(k, "GOWORK") {
			out = append(out, v)
		}
	}
	if file == "" {
		return out
	}
	return append(out, "GOWORK="+file)
}

func (w *Workspace) Env(env []string) []string {
	if w == nil {
		return pinned(env, "off")
	}
	file := filepath.Join(w.Root, w.WorkFileRel)
	if env == nil {
		return WorkspaceEnv(file)
	}
	return pinned(env, file)
}

// TestEnv preserves the caller's environment for compiled tests. A checkout
// created by Rebase must not use the caller's absolute path back to HEAD.
func (w *Workspace) TestEnv() []string {
	if w != nil && w.rebased && filepath.IsAbs(os.Getenv("GOWORK")) {
		return pinned(nil, "")
	}
	return os.Environ()
}

// CheckGoFlags includes settings persisted with go env -w. Go accepts only
// one overlay, which we need to prevent writes to go.work.sum.
func (w *Workspace) CheckGoFlags(ctx context.Context, env []string) error {
	cmd := exec.CommandContext(ctx, "go", "env", "GOFLAGS")
	cmd.Dir = w.Root
	cmd.Env = w.Env(env)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go env GOFLAGS: %w", err)
	}
	// GOFLAGS permits single or double quotes around entire flags. Keep
	// embedded spaces in values such as -ldflags together.
	const space = " \t\r\n"
	for rest := strings.TrimLeft(string(out), space); rest != ""; rest = strings.TrimLeft(rest, space) {
		var field string
		if rest[0] == '\'' || rest[0] == '"' {
			field, rest, _ = strings.Cut(rest[1:], rest[:1])
		} else if i := strings.IndexAny(rest, space); i >= 0 {
			field, rest = rest[:i], rest[i:]
		} else {
			field, rest = rest, ""
		}
		name, _, _ := strings.Cut(field, "=")
		if name == "-overlay" || name == "--overlay" {
			return errors.New("-workspace conflicts with -overlay in GOFLAGS")
		}
	}
	return nil
}

// Go selects readonly or vendor in workspace mode, including explicit
// GOFLAGS. The overlay prevents even readonly builds from updating sums.
func (w *Workspace) BuildFlags() []string {
	if w == nil {
		return nil
	}
	return []string{"-overlay=" + filepath.Join(w.temp, "overlay.json")}
}

func (w *Workspace) Configure(cmd *exec.Cmd) {
	if w != nil && len(cmd.Args) > 1 && (cmd.Args[1] == "list" || cmd.Args[1] == "test") {
		// Relative patterns and GOWORK must agree even for symlinked
		// temporary roots (e.g. /var and /private/var on macOS).
		cmd.Dir = w.Root
		cmd.Args = slices.Insert(cmd.Args, 2, w.BuildFlags()...)
	}
	cmd.Env = w.Env(cmd.Environ())
}

func (w *Workspace) Close() {
	if w != nil && w.temp != "" {
		_ = os.RemoveAll(w.temp)
	}
}

func Hint(dir string, err error) error {
	if err == nil {
		return nil
	}
	dir, _ = filepath.Abs(dir)
	for ; dir != ""; dir = filepath.Dir(dir) {
		if _, e := os.Stat(filepath.Join(dir, "go.work")); e == nil {
			return fmt.Errorf("%w (single-module mode ignores go.work, try -workspace)", err)
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	return err
}

// Discover never follows an ambient workfile above the repository. A nested
// workfile must be selected from below it or pinned explicitly via GOWORK.
func Discover(ctx context.Context, root string) (*Workspace, error) {
	env := os.Getenv("GOWORK")
	if env == "off" {
		return nil, ErrOff
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	dir, _ := os.Getwd()
	dir, _ = filepath.EvalSymlinks(dir)
	if rel, e := filepath.Rel(root, dir); e != nil || !filepath.IsLocal(rel) {
		dir = root
	}
	var file string
	for {
		candidate := filepath.Join(dir, "go.work")
		if _, e := os.Lstat(candidate); !os.IsNotExist(e) {
			file = candidate
			break
		}
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	if env != "" && env != "auto" {
		// Resolve aliases of the checkout itself (e.g. /var on macOS).
		parent, err := filepath.EvalSymlinks(filepath.Dir(env))
		pinnedFile := filepath.Join(parent, filepath.Base(env))
		if err != nil || !filepath.IsAbs(env) || file != "" && pinnedFile != file {
			return nil, fmt.Errorf("conflicting GOWORK %q", env)
		}
		file = pinnedFile
	}
	if file == "" {
		return nil, errors.New("-workspace requires an in-repository go.work")
	}
	rel, err := filepath.Rel(root, file)
	if err != nil || !filepath.IsLocal(rel) || filepath.Base(rel) != "go.work" {
		return nil, fmt.Errorf("invalid or external GOWORK %q", file)
	}
	return load(ctx, root, filepath.ToSlash(rel))
}

// Rebase validates the new checkout independently, ignoring HEAD's absolute
// GOWORK. The caller owns the returned workspace and must close it.
func (w *Workspace) Rebase(ctx context.Context, root string) (*Workspace, error) {
	if w == nil {
		return nil, nil
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	base, err := load(ctx, real, w.WorkFileRel)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(base.Modules, w.Modules) {
		base.Close()
		return nil, errors.New("workspace membership changed")
	}
	base.rebased = real != w.Root
	return base, nil
}

type metadata struct {
	Module  struct{ Path string }
	Use     []struct{ DiskPath string }
	Replace []struct {
		Old, New struct{ Path, Version string }
	}
}

func inspect(ctx context.Context, root, file, kind string) (metadata, error) {
	var m metadata
	real, err := filepath.EvalSymlinks(file)
	if err != nil || real != file {
		return m, fmt.Errorf("missing or symlinked %s", file)
	}
	if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
		return m, fmt.Errorf("invalid %s", file)
	}
	cmd := exec.CommandContext(ctx, "go", kind, "edit", "-json", file)
	cmd.Dir = root
	cmd.Env = SingleModeEnv()
	data, err := cmd.Output()
	if err != nil {
		return m, fmt.Errorf("inspect %s: %w", file, err)
	}
	if err = json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	seen := map[string]bool{}
	destinations := map[string]bool{}
	for _, r := range m.Replace {
		if r.New.Version != "" {
			continue
		}
		dest, err := local(root, filepath.Dir(file), r.New.Path)
		if err != nil {
			return m, fmt.Errorf("replace in %s: %w", file, err)
		}
		key := r.Old.Path + "@" + r.Old.Version
		if seen[key] || destinations[dest] {
			return m, fmt.Errorf("duplicate replace %s in %s", key, file)
		}
		seen[key] = true
		destinations[dest] = true
	}
	return m, nil
}

func local(root, base, s string) (string, error) {
	if s == "" || filepath.IsAbs(s) || strings.ContainsAny(s, "\\:\n\r") {
		return "", fmt.Errorf("nonportable module directory %q", s)
	}
	file := filepath.Join(base, filepath.FromSlash(s), "go.mod")
	real, err := filepath.EvalSymlinks(file)
	if err != nil || file != real {
		return "", fmt.Errorf("missing or symlinked module %q", s)
	}
	rel, err := filepath.Rel(root, filepath.Dir(real))
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("module %q outside repository", s)
	}
	if !portable(filepath.ToSlash(rel)) {
		return "", fmt.Errorf("nonportable module directory %q", s)
	}
	if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("invalid go.mod at %q", s)
	}
	return filepath.ToSlash(rel), nil
}

func load(ctx context.Context, root, rel string) (*Workspace, error) {
	file := filepath.Join(root, rel)
	data, err := inspect(ctx, root, file, "work")
	if err != nil {
		return nil, err
	}
	w := &Workspace{Root: root, WorkFileRel: rel}
	for _, use := range data.Use {
		dir, err := local(root, filepath.Dir(file), use.DiskPath)
		if err != nil {
			return nil, err
		}
		m, err := inspect(ctx, root, filepath.Join(root, dir, "go.mod"), "mod")
		if err != nil {
			return nil, err
		}
		w.Modules = append(w.Modules, Module{m.Module.Path, dir})
	}
	slices.SortFunc(w.Modules, func(a, b Module) int { return strings.Compare(a.ModulePath, b.ModulePath) })
	if err = Validate(Multi, rel, w.Modules, Version, SymbolVersion); err != nil {
		return nil, err
	}
	if err := w.CheckGoFlags(ctx, nil); err != nil {
		return nil, err
	}
	sum := file + ".sum"
	if st, e := os.Lstat(sum); e == nil && !st.Mode().IsRegular() {
		return nil, fmt.Errorf("invalid %s", sum)
	}
	contents, err := os.ReadFile(sum)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	w.temp, err = os.MkdirTemp("", "testtools-work-")
	if err != nil {
		return nil, err
	}
	replacement := ""
	if contents != nil {
		replacement = filepath.Join(w.temp, "sum")
		if err = os.WriteFile(replacement, contents, 0600); err != nil {
			w.Close()
			return nil, err
		}
	}
	overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{sum: replacement}})
	if err = os.WriteFile(filepath.Join(w.temp, "overlay.json"), overlay, 0600); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}
