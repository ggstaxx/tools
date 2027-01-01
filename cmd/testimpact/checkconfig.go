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
)

func runCheckConfigCmd(ctx context.Context, args []string) error {
	return checkConfig(ctx, args, os.Stdout)
}

func checkConfig(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	audit := fs.Bool("audit", false, "report unconfigured test capabilities")
	strict := fs.Bool("strict", false, "fail on high-confidence audit findings")
	indexPath := fs.String("index", "", "optional coverage index for audit")
	cfgPath := fs.String("config", "", "path to repository config (.yaml, .yml, or .json)")
	noConfig := fs.Bool("no-config", false, "ignore auto-discovered config files and check built-in defaults")
	tags := fs.String("tags", "", "build tags used when listing module packages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*audit && (*strict || *indexPath != "") {
		return fmt.Errorf("-strict and -index require -audit")
	}
	repoRoot, modRoot, modRel, err := resolveModuleLayout(ctx)
	if err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath, repoRoot, *noConfig, modRoot)
	if err != nil {
		return err
	}
	modPath, err := modulePath(ctx, modRoot)
	if err != nil {
		return err
	}
	graph, err := loadPkgGraph(ctx, modRoot, modPath, modRel, *tags, cfg)
	if err != nil {
		return err
	}
	issues := cfg.ValidateAgainstPackages(modPath, graph.knownPackages())
	if len(issues) > 0 {
		return fmt.Errorf("config validation failed:\n  - %s", strings.Join(issues, "\n  - "))
	}
	if *audit {
		high, err := auditConfig(ctx, out, graph, cfg, repoRoot, modRoot, *tags, *indexPath)
		if err != nil {
			return err
		}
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

func auditConfig(ctx context.Context, out io.Writer, graph *pkgGraph, cfg *config.Config, root, modDir, tags, indexPath string) (int, error) {
	covered := map[string][]string{}
	if indexPath != "" {
		idx, err := indexfmt.ReadIndex(indexPath)
		if err != nil {
			return 0, err
		}
		if idx.ModulePath != graph.modPath || idx.ModuleRel != graph.modRel {
			return 0, fmt.Errorf("audit index module mismatch")
		}
		for i, hits := range coveredSymbols(idx) {
			pkg := idx.Packages[idx.Cohorts[i].PkgID]
			covered[pkg] = append(covered[pkg], hits...)
		}
		fmt.Fprintln(out, tierSummary(idx.Cohorts))
	}
	high := 0
	known := graph.knownPackages()
	for _, pkg := range known {
		node := graph.nodes[pkg]
		if len(node.TestGoFiles)+len(node.XTestGoFiles) == 0 {
			continue
		}
		a, err := capability.Load(ctx, capability.PackageInput{Root: root, ModuleDir: modDir, ImportPath: pkg, Tags: tags})
		if err != nil {
			return 0, fmt.Errorf("audit %s: %w", pkg, err)
		}
		assets, binaries := cfg.DependencyConsumer(pkg, graph.modPath)
		always := cfg.IsAlwaysAllPackage(pkg, graph.modPath)
		result := a.Analyze(capability.CohortInput{CoveredSymbols: covered[pkg], AlwaysAll: always, AssetOrBinaryConsumer: assets || binaries})
		for _, f := range result.AuditFindings {
			var rule string
			switch f.Kind {
			case "exec":
				if binaries || always {
					continue
				}
				rule = "deps.binaries or tests.always_all"
			case "file_read":
				consumers, _ := cfg.MatchAssetConsumers(f.Path, graph.modPath, known)
				if always || slices.Contains(consumers, pkg) {
					continue
				}
				rule = "deps.assets or tests.always_all"
			case "process_global":
				if cfg.IsNoSplitPackage(pkg, graph.modPath) {
					continue
				}
				rule = "tests.no_split"
			default:
				continue
			}
			confidence := f.Confidence
			if confidence == "high" {
				high++
				confidence = "high-confidence"
			}
			fmt.Fprintf(out, "%s:%d: %s %s (%s): %s; configure %s\n", f.File, f.Line, confidence, f.Kind, pkg, f.Detail, rule)
		}
	}
	return high, nil
}
