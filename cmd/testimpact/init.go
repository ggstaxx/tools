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
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
)

func initConfig(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	path := fs.String("out", ".github/testtools.yaml", "repository-relative config path")
	write := fs.Bool("write", false, "create the config instead of printing it")
	force := fs.Bool("force", false, "allow -write to replace an existing regular file")
	tags := fs.String("tags", "", "build tags for package discovery and audit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *force && !*write {
		return fmt.Errorf("-force requires -write")
	}
	root, dir, rel, err := resolveModuleLayout(ctx)
	if err != nil {
		return err
	}
	mod, err := modulePath(ctx, dir)
	if err != nil {
		return err
	}
	cfg := config.Default()
	graph, err := loadPkgGraph(ctx, dir, mod, rel, *tags, cfg)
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
	return string(data)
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
	e2e := starter && slices.ContainsFunc(known, func(pkg string) bool {
		return pkg == graph.modPath+"/e2e" || strings.HasPrefix(pkg, graph.modPath+"/e2e/")
	})
	if e2e || len(noSplit) > 0 {
		fmt.Fprintln(&b, "tests:")
	}
	if e2e {
		fmt.Fprintln(&b, `  always_all: ["e2e/..."]`)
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

func writeStarter(repo, name string, data []byte, force bool) error {
	if slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "..") {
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
	dir := "."
	for _, part := range strings.Split(filepath.ToSlash(filepath.Dir(name)), "/") {
		dir = filepath.Join(dir, part)
		info, err := root.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(dir, 0755); err != nil {
				return err
			}
			defer root.Remove(dir) // Roll back empty directories on failure.
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("unsafe output directory %q", dir)
		}
	}
	if info, err := root.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe output %q", name)
		}
		// Unix exposes the link count via a platform-specific Stat_t.
		// On systems without it, Rename still never writes through an alias.
		if stat := reflect.Indirect(reflect.ValueOf(info.Sys())); stat.Kind() == reflect.Struct {
			if links := stat.FieldByName("Nlink"); links.CanUint() && links.Uint() > 1 {
				return fmt.Errorf("refusing hard-linked output %q", name)
			}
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
	temp := filepath.Join(dir, ".testtools-"+rand.Text())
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
