package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/workspace"
)

func initConfig(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	path := fs.String("out", ".github/testtools.yaml", "repository-relative config path")
	write := fs.Bool("write", false, "create the config instead of printing it")
	force := fs.Bool("force", false, "allow -write to replace an existing regular file")
	tags := fs.String("tags", "", "build tags for package discovery and audit")
	var override *bool
	workspace.Flag(fs, &override)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *force && !*write {
		return fmt.Errorf("-force requires -write")
	}
	// Reject module edits before discovery, including flags saved by go env -w.
	flags := os.Getenv("GOFLAGS")
	if flags == "" {
		cmd := exec.CommandContext(ctx, "go", "env", "GOFLAGS")
		workspace.From(ctx).Configure(cmd)

		value, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("go env GOFLAGS: %w", err)
		}
		flags = string(value)
	}
	for _, flag := range strings.FieldsFunc(flags, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n'\"", r)
	}) {
		if flag == "-mod=mod" || flag == "--mod=mod" {
			return errors.New("init refuses GOFLAGS=-mod=mod because it can modify go.mod")
		}
	}
	root, dir, rel, err := resolveModuleLayout(ctx)
	if err != nil {
		return err
	}
	cfg, err := config.LoadForScope("", root, false, override, dir)
	if err != nil {
		cfg = config.Default()
	}

	w, err := cfg.OpenWorkspace(ctx, root, override)
	if err != nil {
		return err
	}
	defer w.Close()
	ctx = workspace.With(ctx, w)
	if w != nil {
		dir, rel = root, ""
	}
	mod, err := modulePath(ctx, dir)
	if err != nil {
		return err
	}
	cfg = config.Default()
	graph, err := loadPkgGraph(ctx, diagnostics, dir, mod, rel, *tags, cfg)
	if err != nil {
		return err
	}
	report, err := collectAudit(ctx, graph, cfg, root, dir, *tags, "")
	if err != nil {
		return err
	}
	var globals []string
	for _, name := range []string{".github/actions", ".github/workflows"} {
		info, err := os.Stat(filepath.Join(root, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			globals = append(globals, name+"/**")
		}
	}
	data, err := suggestions(graph, report.findings, globals, true)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !*write {
		_, err = out.Write(data)
		return err
	}
	if err := writeStarter(root, *path, data, *force); err != nil {
		return err
	}
	fmt.Fprintf(diagnostics, "wrote %s\n", *path)
	return nil
}

// Use singleton character classes because CompileGlob interprets a
// backslash as a directory separator, even on Unix.
func literalGlob(path string) (string, bool) {
	if strings.Contains(path, "\\") || !utf8.ValidString(path) {
		return "", false
	}
	var b strings.Builder
	for _, r := range path {
		if strings.ContainsRune("*?[]{}", r) {
			fmt.Fprintf(&b, "[%c]", r)
		} else {
			b.WriteRune(r)
		}
	}
	pattern := b.String()
	g, err := config.CompileGlob(pattern)
	return pattern, err == nil && g.Match(path)
}

// JSON string arrays are also quoted YAML flow sequences.
func yamlList(items []string) string {
	data, _ := json.Marshal(items)
	// JSON permits raw DEL and C1 controls in strings. YAML does not.
	var b strings.Builder
	for _, r := range string(data) {
		if r >= 0x7f && r <= 0x9f || r == 0xfffe || r == 0xffff {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func suggestions(graph *pkgGraph, findings []capability.AuditFinding, globals []string, starter bool) ([]byte, error) {
	known := graph.knownPackages()
	noSplit := map[string]bool{}
	consumers := map[string]map[string]bool{}
	comments := map[string]bool{}
	for _, f := range findings {
		pkg := strings.TrimPrefix(f.Package, graph.modPath+"/")
		if f.Package == graph.modPath {
			pkg = "."
		} else if config.ResolvePkgSpec(graph.modPath, pkg) != f.Package {
			pkg = f.Package
		}
		switch f.Kind {
		case "process_global":
			noSplit[pkg] = true
		case "file_read":
			if consumers[f.Path] == nil {
				consumers[f.Path] = map[string]bool{}
			}
			consumers[f.Path][pkg] = true
		case "exec":
			comments[fmt.Sprintf("# Review exec in %q before configuring deps.binaries or tests.always_all.", pkg)] = true
		}
	}
	// Combine paths only if their complete sets of consumers agree.
	groups := map[string][]string{}
	for _, path := range slices.Sorted(maps.Keys(consumers)) {
		glob, ok := literalGlob(path)
		packages := yamlList(slices.Sorted(maps.Keys(consumers[path])))
		if !ok {
			comments[fmt.Sprintf("# Review file_read %q for %s (cannot encode as literal glob).", path, packages)] = true
			continue
		}
		groups[packages] = append(groups[packages], glob)
	}
	var b bytes.Buffer
	fmt.Fprintln(&b, "version: 1")
	if graph.work != nil {
		fmt.Fprintln(&b, "workspace: true")
	}
	if len(globals) > 0 {
		fmt.Fprintf(&b, "files:\n  global: %s\n", yamlList(globals))
	}
	if starter {
		if len(globals) == 0 {
			fmt.Fprintln(&b, "# files:")
		}
		fmt.Fprintln(&b, `  # ignore: ["docs/**", "**/*.md"]  # Only if tests never read these files.`)
	}
	if len(groups) > 0 {
		fmt.Fprintln(&b, "deps:\n  assets:")
		for _, packages := range slices.Sorted(maps.Keys(groups)) {
			fmt.Fprintf(&b, "    - match: %s\n      packages: %s\n", yamlList(groups[packages]), packages)
		}
	}
	var patterns []string
	if starter {
		modules := []string{graph.modPath}
		if graph.work != nil {
			modules = nil
			for _, m := range graph.work.Modules {
				modules = append(modules, m.ModulePath)
			}
		}
		for _, mod := range modules {
			if slices.ContainsFunc(known, func(pkg string) bool { return pkg == mod+"/e2e" || strings.HasPrefix(pkg, mod+"/e2e/") }) {
				pattern := "e2e/..."
				if graph.work != nil || mod == "e2e" {
					pattern = mod + "/e2e/..."
				}
				patterns = append(patterns, pattern)
			}
		}
	}
	if len(patterns) > 0 || len(noSplit) > 0 {
		fmt.Fprintln(&b, "tests:")
	}
	if len(patterns) > 0 {
		fmt.Fprintf(&b, "  always_all: %s\n", yamlList(patterns))
	}
	if len(noSplit) > 0 {
		fmt.Fprintf(&b, "  no_split: %s\n", yamlList(slices.Sorted(maps.Keys(noSplit))))
	}
	for _, comment := range slices.Sorted(maps.Keys(comments)) {
		fmt.Fprintln(&b, comment)
	}
	cfg, err := config.DecodeBytes(b.Bytes())
	if err != nil {
		return nil, err
	}
	if issues := cfg.ValidateAgainstPackages(graph.modPath, known); len(issues) > 0 {
		return nil, fmt.Errorf("generated config: %s", strings.Join(issues, ", "))
	}
	return b.Bytes(), nil
}

func writeStarter(repo, name string, data []byte, force bool) (err error) {
	_, base := filepath.Split(name)
	if base == "" || base == "." || slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..") {
		return fmt.Errorf("unsafe output path %q", name)
	}
	if filepath.IsAbs(name) {
		rel, err := filepath.Rel(repo, name)
		if err != nil {
			return err
		}
		name = rel
	}
	if !filepath.IsLocal(name) || name == "." {
		return fmt.Errorf("unsafe output path %q", name)
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer root.Close()
	for part := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(name)), "/") {
		if part == "." {
			continue
		}
		parent := root
		info, statErr := parent.Lstat(part)
		if errors.Is(statErr, os.ErrNotExist) {
			if err := parent.Mkdir(part, 0755); err != nil {
				return err
			}
			info, statErr = parent.Lstat(part)
			defer func() {
				if err != nil && info != nil && info.IsDir() {
					// Only roll back an empty directory that is still in place.
					if current, e := parent.Lstat(part); e == nil && os.SameFile(info, current) {
						parent.Remove(part)
					}
				}
			}()
		}
		if statErr != nil {
			return statErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("unsafe output directory %q", part)
		}
		root, err = parent.OpenRoot(part)
		if err != nil {
			return err
		}
		defer root.Close()
		// OpenRoot follows relative links. Check that we pinned the directory
		// we inspected even if the entry changed between Lstat and OpenRoot.
		opened, err := root.Stat(".")
		if err != nil {
			return err
		}
		if !os.SameFile(info, opened) {
			return fmt.Errorf("output directory %q changed", part)
		}
	}
	return publishStarter(root, base, data, force)
}

func publishStarter(root *os.Root, name string, data []byte, force bool) error {
	if info, err := root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe output %q", name)
		}
		linked, err := starterHardLinked(root, name, info)
		if err != nil {
			return err
		}
		if linked {
			return fmt.Errorf("refusing hard-linked output %q", name)
		}
		if !force {
			return fmt.Errorf("%s already exists (use -force to replace)", name)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Publish a complete file in one operation. Link cannot replace a
	// concurrent creator. Rename replaces the directory entry, never writing
	// through an existing link.
	temp := ".testtools-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if force {
		return root.Rename(temp, name)
	}
	return root.Link(temp, name)
}
