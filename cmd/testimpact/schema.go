package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ggstaxx/tools/internal/planfmt"
)

// BuildIdentity uniquely identifies the Go toolchain and build configuration
// used to produce an index. Any mismatch invalidates exact index reuse.
type BuildIdentity struct {
	GoVersion    string `json:"go_version"`
	GOOS         string `json:"goos"`
	GOARCH       string `json:"goarch"`
	CGOEnabled   string `json:"cgo_enabled"`
	BuildTags    string `json:"build_tags"`
	GoExperiment string `json:"goexperiment"`
	GoWork       string `json:"gowork"`
}

func currentBuildIdentity(ctx context.Context, dir, buildTags string) (BuildIdentity, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json",
		"GOVERSION", "GOOS", "GOARCH", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK",
	)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return BuildIdentity{}, fmt.Errorf("go env -json: %w", err)
	}
	var env struct {
		GOVERSION    string `json:"GOVERSION"`
		GOOS         string `json:"GOOS"`
		GOARCH       string `json:"GOARCH"`
		CGO_ENABLED  string `json:"CGO_ENABLED"`
		GOEXPERIMENT string `json:"GOEXPERIMENT"`
		GOWORK       string `json:"GOWORK"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return BuildIdentity{}, fmt.Errorf("decode go env: %w", err)
	}
	gowork := "off"
	if env.GOWORK != "" && env.GOWORK != "off" {
		gowork = "on"
	}
	return BuildIdentity{
		GoVersion:    env.GOVERSION,
		GOOS:         env.GOOS,
		GOARCH:       env.GOARCH,
		CGOEnabled:   env.CGO_ENABLED,
		BuildTags:    strings.TrimSpace(buildTags),
		GoExperiment: env.GOEXPERIMENT,
		GoWork:       gowork,
	}, nil
}

// Cohort is a deterministic, process-level group of tests within one package.
type Cohort struct {
	ID              int      `json:"id"`
	PkgID           int      `json:"pkg_id"`
	Name            string   `json:"name"`
	Tests           []string `json:"tests"`
	Uncertain       bool     `json:"uncertain,omitempty"`
	UncertainReason string   `json:"uncertain_reason,omitempty"`
}

// Index stores the cohort-level dynamic coverage inverted index.
type Index struct {
	SchemaVersion     int                 `json:"schema_version"`
	BuildIdentity     BuildIdentity       `json:"build_identity"`
	ConfigDigest      string              `json:"config_digest,omitempty"`
	CoverPkg          string              `json:"cover_pkg,omitempty"`
	BaseCommit        string              `json:"base_commit"`
	GeneratedAt       string              `json:"generated_at"`
	Shards            []string            `json:"shards,omitempty"`
	Packages          []string            `json:"packages"`
	Cohorts           []Cohort            `json:"cohorts"`
	Symbols           map[string][]int    `json:"symbols"`
	PkgAllTests       map[string][]string `json:"pkg_all_tests"`
	UnindexedPackages []string            `json:"unindexed_packages"`
}

func writeIndexGzip(path string, idx *Index) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz, err := gzip.NewWriterLevel(f, gzip.BestCompression)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	enc := json.NewEncoder(gz)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(idx); err != nil {
		_ = gz.Close()
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readIndexGzip(path string) (*Index, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("gzip reader: %w", err)
	}
	defer gz.Close()
	var idx Index
	if err := json.NewDecoder(gz).Decode(&idx); err != nil {
		return nil, fmt.Errorf("decode index: %w", err)
	}
	if idx.SchemaVersion != planfmt.SchemaVersion {
		return nil, fmt.Errorf("unsupported index schema_version %d (want %d)", idx.SchemaVersion, planfmt.SchemaVersion)
	}
	return &idx, nil
}
