package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/ggstaxx/tools/internal/config"
)

func runCheckConfigCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check-config", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to repository config (.yaml, .yml, or .json)")
	noConfig := fs.Bool("no-config", false, "ignore auto-discovered config files and check built-in defaults")
	tags := fs.String("tags", "", "build tags used when listing module packages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	repoRoot, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	cfg, err := config.Load(*cfgPath, repoRoot, *noConfig)
	if err != nil {
		return err
	}
	modPath, err := modulePath(ctx, repoRoot)
	if err != nil {
		return err
	}
	graph, err := loadPkgGraph(ctx, repoRoot, modPath, *tags, cfg)
	if err != nil {
		return err
	}
	issues := cfg.ValidateAgainstPackages(modPath, graph.knownPackages())
	if len(issues) > 0 {
		return fmt.Errorf("config validation failed:\n  - %s", strings.Join(issues, "\n  - "))
	}
	src := cfg.SourcePath()
	if src == "" {
		src = "(built-in defaults)"
	}
	fmt.Printf("testimpact check-config: ok (%s, %d module packages, index_digest=%s)\n",
		src, len(graph.nodes), shortSHA(cfg.IndexDigest(modPath)))
	return nil
}
