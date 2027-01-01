package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

type affectedCohort struct {
	Package string   `json:"package"`
	Cohort  string   `json:"cohort"`
	Tests   []string `json:"tests"`
	Reason  string   `json:"uncertain_reason,omitempty"`
}

type affectedReport struct {
	Notice    string                      `json:"notice"`
	Warning   string                      `json:"warning,omitempty"`
	Symbols   map[string][]affectedCohort `json:"symbols"`
	Uncertain []affectedCohort            `json:"uncertain"`
	Unindexed []string                    `json:"unindexed"`
	Reverse   []string                    `json:"reverse_dependents,omitempty"`
}

func runAffectedCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("affected", flag.ContinueOnError)
	file := fs.String("index", "", "coverage index")
	filter := fs.String("pkg", "", "filter test package import paths by substring")
	asJSON := fs.Bool("json", false, "write JSON")
	scope := artifactFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := scope.open(ctx)
	if err != nil {
		return err
	}
	defer w.Close()
	if *file == "" || fs.NArg() == 0 {
		return fmt.Errorf("affected requires -index and at least one query")
	}
	idx, err := indexfmt.ReadIndex(*file) // validates versions and cohort references
	if err != nil {
		return err
	}
	if !w.Matches(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules) {
		return fmt.Errorf("index workspace scope mismatch")
	}
	report := localAffected(workspace.With(ctx, w), idx, *file, fs.Args(), *filter)
	return report.write(os.Stdout, *asJSON)
}

func localAffected(ctx context.Context, idx *Index, file string, queries []string, filter string) affectedReport {
	var graph *depGraph
	var warning string
	root, mod, rel, err := resolveModuleLayout(ctx)
	head, gitErr := gitOutput(ctx, root, "rev-parse", "HEAD")
	if err != nil || gitErr != nil || head != idx.BaseCommit || rel != idx.ModuleRel || requireCleanCheckout(ctx, root, file) != nil {
		warning = "HEAD or worktree differs from the indexed checkout or could not be verified"
	} else if ident, err := indexfmt.CurrentBuildIdentity(ctx, mod, idx.BuildIdentity.BuildTags, workspace.From(ctx).Env(nil)); err != nil {
		warning = fmt.Sprintf("reverse dependency graph omitted: cannot verify local build identity: %v", err)
	} else if ident != idx.BuildIdentity {
		warning = "reverse dependency graph omitted: build identity mismatch between local checkout and index"
	} else {
		graph, err = loadDepGraph(ctx, os.Stderr, root, mod, idx.BuildIdentity.BuildTags, nil)
		if err != nil {
			warning = "reverse dependency graph unavailable"
		}
	}
	report := queryAffected(idx, graph, queries, filter)
	report.Warning = warning
	return report
}

func queryAffected(idx *Index, g *depGraph, queries []string, filter string) affectedReport {
	report := affectedReport{
		Notice:  fmt.Sprintf("Observed historical dynamic coverage hits at commit %s — not a complete safe test set", idx.BaseCommit),
		Symbols: map[string][]affectedCohort{}, Uncertain: []affectedCohort{}, Unindexed: []string{},
	}
	row := func(c Cohort) affectedCohort {
		return affectedCohort{idx.Packages[c.PkgID], c.Name, c.Tests, c.UncertainReason}
	}
	seeds := map[string]bool{}
	w := &workspace.Workspace{Modules: idx.WorkspaceModules}
	ownerFor := func(file string) string {
		if idx.Scope == workspace.Multi {
			return w.Import(path.Dir(file))
		}
		return importPathForFile(idx.ModulePath, file)
	}
	for _, q := range queries {
		var pkg, file string
		switch {
		case strings.Contains(q, "::"):
			file, _, _ = strings.Cut(q, "::")
		case strings.HasSuffix(q, ".go"):
			file = path.Clean(q)
		case strings.HasPrefix(q, "./"):
			pkg = path.Join(idx.ModulePath, q)
			if idx.Scope == workspace.Multi {
				pkg = w.Import(path.Clean(q))
			}
		case idx.Scope == workspace.Multi && w.Dir(q) != "" || idx.ModulePath != "" && strings.HasPrefix(q, idx.ModulePath):
			pkg = q
		}
		if pkg != "" {
			seeds[pkg] = true
		}
		if file != "" {
			seeds[ownerFor(file)] = true
		}
		for sym, ids := range idx.Symbols {
			src, name, _ := strings.Cut(sym, "::")
			owner := ownerFor(src)
			switch {
			case strings.Contains(q, "::"):
				if sym != q {
					continue
				}
			case file != "":
				if src != file {
					continue
				}
			case pkg != "":
				if owner != pkg {
					continue
				}
			default:
				if !strings.Contains(name, q) {
					continue
				}
			}
			seeds[owner] = true
			var hits []affectedCohort
			for _, id := range ids {
				hit := row(idx.Cohorts[id])
				if strings.Contains(hit.Package, filter) {
					hits = append(hits, hit)
				}
			}
			if filter == "" || len(hits) > 0 {
				report.Symbols[sym] = hits
			}
		}
	}
	if g != nil {
		for pkg := range g.dependents(slices.Collect(maps.Keys(seeds))) {
			if !seeds[pkg] && strings.Contains(pkg, filter) && (slices.Contains(idx.Packages, pkg) || slices.Contains(idx.UnindexedPackages, pkg)) {
				report.Reverse = append(report.Reverse, pkg)
			}
		}
		slices.Sort(report.Reverse)
	}
	for _, c := range idx.Cohorts {
		if c.Uncertain && strings.Contains(idx.Packages[c.PkgID], filter) {
			report.Uncertain = append(report.Uncertain, row(c))
		}
	}
	for _, pkg := range idx.UnindexedPackages {
		if strings.Contains(pkg, filter) {
			report.Unindexed = append(report.Unindexed, pkg)
		}
	}
	return report
}

func (r affectedReport) write(w io.Writer, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(w).Encode(r)
	}
	var b strings.Builder
	fmt.Fprintln(&b, r.Notice)
	if r.Warning != "" {
		fmt.Fprintln(&b, "Warning:", r.Warning)
	}
	printRows := func(rows []affectedCohort) {
		for _, c := range rows {
			fmt.Fprintf(&b, "  %s [%s] %s %s\n", c.Package, c.Cohort, strings.Join(c.Tests, ", "), c.Reason)
		}
	}
	fmt.Fprintf(&b, "Matching symbols (%d):\n", len(r.Symbols))
	for _, sym := range slices.Sorted(maps.Keys(r.Symbols)) {
		fmt.Fprintln(&b, sym)
		printRows(r.Symbols[sym])
	}
	fmt.Fprintln(&b, "Uncertain cohorts:")
	printRows(r.Uncertain)
	fmt.Fprintln(&b, "Unindexed packages:", strings.Join(r.Unindexed, ", "))
	if len(r.Reverse) > 0 {
		fmt.Fprintln(&b, "Reverse dependents:", strings.Join(r.Reverse, ", "))
	}
	_, err := io.WriteString(w, b.String())
	return err
}
