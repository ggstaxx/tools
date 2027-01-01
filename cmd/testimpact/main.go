// Command testimpact builds and queries process-level cohort coverage inverted
// indexes for Go PR test impact analysis.
//
// Subcommands:
//
//	testimpact run          [flags] [packages...]  plan and run impacted tests locally
//	testimpact index        [flags] [packages...]  collect cohort coverage into a gzipped JSON index
//	testimpact affected     [flags] query...       query historical dynamic coverage
//	testimpact merge        [flags] shard1 ...     merge disjoint shard indexes
//	testimpact plan         [flags] [packages...]  generate a testfast plan.json from base..head
//	testimpact explain      [flags]                explain a plan.json (savings, widening causes, per-pkg reasons)
//	testimpact shadow       [flags]                evaluate missed failures against testfast -events
//	testimpact init         [flags]                generate a starter config
//	testimpact check-config [flags]                validate config globs, regexps, and package patterns
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/ggstaxx/tools/internal/workspace"
)

// version is stamped at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "affected":
		err = runAffectedCmd(ctx, os.Args[2:])
	case "run":
		err = runCmd(ctx, os.Args[2:], os.Stdout, os.Stderr)
	case "index":
		err = runIndexCmd(ctx, os.Args[2:])
	case "merge":
		err = runMergeCmd(os.Args[2:])
	case "plan":
		err = runPlanCmd(ctx, os.Args[2:])
	case "explain":
		err = runExplainCmd(os.Args[2:])
	case "shadow":
		err = runShadowCmd(os.Args[2:])
	case "init":
		err = initConfig(ctx, os.Args[2:], os.Stdout, os.Stderr)
	case "check-config":
		err = runCheckConfigCmd(ctx, os.Args[2:])
	case "version", "-version", "--version":
		fmt.Printf("testimpact %s\n", version)
		return
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "testimpact: unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "testimpact:", err)
		if errors.Is(err, workspace.ErrOff) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: testimpact <run|index|affected|merge|plan|explain|shadow|init|check-config|version> [flags] [args...]")
}
