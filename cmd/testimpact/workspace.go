package main

import (
	"context"
	"flag"
	"os"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/workspace"
)

// Artifact consumers can still inspect single-module artifacts outside Git.
// Workspace consumers verify the recorded manifest against the local checkout.
type scopeFlags struct {
	override *bool
	config   string
	noConfig bool
}

func artifactFlags(fs *flag.FlagSet) *scopeFlags {
	o := new(scopeFlags)
	workspace.Flag(fs, &o.override)
	fs.StringVar(&o.config, "config", "", "repository config path")
	fs.BoolVar(&o.noConfig, "no-config", false, "disable config discovery")
	return o
}

func (o *scopeFlags) open(ctx context.Context) (*workspace.Workspace, error) {
	root, err := gitOutput(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		root, _ = os.Getwd()
	}
	cfg, err := config.Load(o.config, root, o.noConfig)
	if err != nil {
		return nil, err
	}
	return cfg.OpenWorkspace(ctx, root, o.override)
}

// Discover configuration before requiring a module. In workspace mode the
// checkout anchors both relative package selectors and source keys, so the
// module-relative offset is empty even when invoked from a member.
type commandLayout struct {
	root, mod, rel, listDir string
	work                    *workspace.Workspace
	cfg                     *config.Config
}

func openLayout(ctx context.Context, configPath string, noConfig bool, override *bool) (commandLayout, error) {
	var l commandLayout
	var err error
	l.root, l.mod, l.rel, err = resolveModuleLayout(ctx)
	if err != nil {
		return l, err
	}
	l.cfg, err = config.LoadForScope(configPath, l.root, noConfig, override, l.mod)
	if err != nil {
		return l, err
	}
	l.work, err = l.cfg.OpenWorkspace(ctx, l.root, override)
	if err != nil {
		return l, err
	}
	if l.work != nil {
		l.mod, l.rel, l.listDir = l.root, "", l.root
	} else if l.listDir, err = os.Getwd(); err != nil {
		l.listDir = l.mod
	}
	return l, nil
}
