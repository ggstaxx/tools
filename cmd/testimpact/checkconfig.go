package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

func runCheckConfigCmd(ctx context.Context, args []string) error {
	return checkConfig(ctx, args, os.Stdout)
}

func checkConfig(ctx context.Context, args []string, out io.Writer) error {
	return checkConfigWithWriters(ctx, args, out, os.Stderr)
}

func checkConfigWithWriters(ctx context.Context, args []string, out, diagnostics io.Writer) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	fs.SetOutput(diagnostics)
	suggest := fs.Bool("suggest", false, "emit YAML suggestions for unmatched audit findings")
	audit := fs.Bool("audit", false, "report unconfigured test capabilities")
	strict := fs.Bool("strict", false, "fail on high-confidence audit findings")
	indexPath := fs.String("index", "", "optional coverage index for audit")
	cfgPath := fs.String("config", "", "path to repository config (.yaml, .yml, or .json)")
	noConfig := fs.Bool("no-config", false, "ignore auto-discovered config files and check built-in defaults")
	tags := fs.String("tags", "", "build tags used when listing module packages")
	var override *bool
	workspace.Flag(fs, &override)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*audit && (*suggest || *strict || *indexPath != "") {
		return fmt.Errorf("-suggest, -strict and -index require -audit")
	}
	layout, err := openLayout(ctx, *cfgPath, *noConfig, override)
	if err != nil {
		return err
	}
	defer layout.work.Close()
	ctx = workspace.With(ctx, layout.work)
	repoRoot, modRoot, modRel, cfg := layout.root, layout.mod, layout.rel, layout.cfg
	modPath, err := modulePath(ctx, modRoot)
	if err != nil {
		return err
	}
	graph, err := loadPkgGraph(ctx, diagnostics, modRoot, modPath, modRel, *tags, cfg)
	if err != nil {
		return err
	}
	issues := cfg.ValidateAgainstPackages(modPath, graph.knownPackages())
	if len(issues) > 0 {
		return fmt.Errorf("config validation failed:\n  - %s", strings.Join(issues, "\n  - "))
	}
	if *audit {
		report, err := collectAudit(ctx, graph, cfg, repoRoot, modRoot, *tags, *indexPath)
		if err != nil {
			return err
		}
		if *suggest {
			data, err := suggestions(graph, report.findings, nil, false)
			if err != nil {
				return err
			}
			if _, err = out.Write(data); err != nil {
				return err
			}
			out = diagnostics
		}
		high := report.render(out)
		if *strict && high > 0 {
			return fmt.Errorf("config audit: %d high-confidence findings", high)
		}
	}
	src := cfg.SourcePath()
	if src == "" {
		src = "(built-in defaults)"
	}
	fmt.Fprintf(out, "testimpact check-config: ok (%s, %d module packages, index_digest=%s)\n",
		src, len(graph.nodes), shortSHA(cfg.IndexDigest(modPath)))
	return nil
}

type auditReport struct {
	index    *indexfmt.Index
	findings []capability.AuditFinding
}

func collectAudit(ctx context.Context, graph *pkgGraph, cfg *config.Config, root, modDir, tags, indexPath string) (auditReport, error) {
	var report auditReport
	covered := map[string][]string{}
	if indexPath != "" {
		idx, err := indexfmt.ReadIndex(indexPath)
		if err != nil {
			return auditReport{}, err
		}
		if !workspace.From(ctx).Matches(idx.Scope, idx.WorkFileRel, idx.WorkspaceModules) || idx.ModulePath != graph.modPath || idx.ModuleRel != graph.modRel {
			return auditReport{}, fmt.Errorf("audit index module mismatch")
		}
		for i, hits := range coveredSymbols(idx) {
			pkg := idx.Packages[idx.Cohorts[i].PkgID]
			covered[pkg] = append(covered[pkg], hits...)
		}
		report.index = idx
	}

	known := graph.knownPackages()
	for _, pkg := range known {
		node := graph.nodes[pkg]
		if len(node.TestGoFiles)+len(node.XTestGoFiles) == 0 {
			continue
		}
		a, err := capability.Load(ctx, capability.PackageInput{Root: root, ModuleDir: modDir, ImportPath: pkg, Tags: tags})
		if err != nil {
			return auditReport{}, fmt.Errorf("audit %s: %w", pkg, err)
		}
		assets, binaries := cfg.DependencyConsumer(pkg, graph.modPath)
		always := cfg.IsAlwaysAllPackage(pkg, graph.modPath)
		result := a.Analyze(capability.CohortInput{CoveredSymbols: covered[pkg], AlwaysAll: always, AssetOrBinaryConsumer: assets || binaries})
		for _, f := range result.AuditFindings {
			switch f.Kind {
			case "exec":
				if binaries || always {
					continue
				}
			case "file_read":
				consumers, _ := cfg.MatchAssetConsumers(f.Path, graph.modPath, known)
				if always || slices.Contains(consumers, pkg) {
					continue
				}
			case "process_global":
				if cfg.IsNoSplitPackage(pkg, graph.modPath) {
					continue
				}
			default:
				continue
			}
			f.Package = pkg
			report.findings = append(report.findings, f)
		}
	}
	return report, nil
}

func (r auditReport) render(out io.Writer) int {
	if r.index != nil {
		fmt.Fprintln(out, tierSummary(r.index.Cohorts))
	}
	rules := map[string]string{
		"exec":           "deps.binaries or tests.always_all",
		"file_read":      "deps.assets or tests.always_all",
		"process_global": "tests.no_split",
	}
	high := 0
	for _, f := range r.findings {
		confidence := f.Confidence
		if confidence == "high" {
			high++
			confidence = "high-confidence"
		}
		fmt.Fprintf(out, "%s:%d: %s %s (%s): %s; configure %s\n", f.File, f.Line, confidence, f.Kind, f.Package, f.Detail, rules[f.Kind])
	}
	return high
}
