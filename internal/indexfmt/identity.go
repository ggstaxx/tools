package indexfmt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"

	"github.com/ggstaxx/tools/internal/workspace"
)

// BuildIdentity remains comparable. Raw command-line and compiler flags are
// never serialized or included in diagnostics.
type BuildIdentity struct {
	GoVersion      string `json:"go_version"`
	GOOS           string `json:"goos"`
	GOARCH         string `json:"goarch"`
	ArchLevel      string `json:"arch_level"`
	CGOEnabled     string `json:"cgo_enabled"`
	CGOFlagsDigest string `json:"cgo_flags_digest"`
	BuildTags      string `json:"build_tags"`
	GoExperiment   string `json:"goexperiment"`
	GoFIPS140      string `json:"gofips140"`
	GoDebug        string `json:"godebug"`
	GoFlagsDigest  string `json:"goflags_digest"`
	GoWorkDigest   string `json:"gowork_digest"`
	UnsafeGoFlag   string `json:"unsafe_go_flag,omitempty"` // flag name only
}

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func framedDigest(values ...string) string {
	h := sha256.New()
	for _, v := range values {
		fmt.Fprintf(h, "%d:%s", len(v), v)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (id BuildIdentity) Digest() string {
	b, _ := json.Marshal(id)
	return digest(b)
}

func (id BuildIdentity) Diff(other BuildIdentity) string {
	a, b := reflect.ValueOf(id), reflect.ValueOf(other)
	var fields []string
	for i := range a.NumField() {
		x, y := a.Field(i).String(), b.Field(i).String()
		if x == y {
			continue
		}
		name := a.Type().Field(i).Name
		if strings.HasSuffix(name, "Digest") {
			x, y = x[:min(12, len(x))], y[:min(12, len(y))]
		}
		fields = append(fields, fmt.Sprintf("%s %q -> %q", name, x, y))
	}
	return strings.Join(fields, ", ")
}

func (id BuildIdentity) HasUnsafeGoFlags() bool { return id.UnsafeGoFlag != "" }

func unsafeGoFlag(flags string) string {
	for _, name := range []string{"-overlay", "-toolexec", "-modfile", "-pgo"} {
		if strings.Contains(flags, name) {
			return name
		}
	}
	return ""
}

func CurrentBuildIdentity(ctx context.Context, dir, buildTags string, env []string) (BuildIdentity, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json")
	cmd.Dir = dir
	if env == nil {
		env = workspace.SingleModeEnv()
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return BuildIdentity{}, fmt.Errorf("go env -json: %w", err)
	}
	var values map[string]string
	if err := json.Unmarshal(out, &values); err != nil {
		return BuildIdentity{}, fmt.Errorf("decode go env: %w", err)
	}
	return identityFromEnv(values, buildTags)
}

func identityFromEnv(env map[string]string, tags string) (BuildIdentity, error) {
	archKey := map[string]string{
		"amd64": "GOAMD64", "arm64": "GOARM64", "386": "GO386", "arm": "GOARM",
		"mips": "GOMIPS", "mipsle": "GOMIPS", "mips64": "GOMIPS64", "mips64le": "GOMIPS64",
		"ppc64": "GOPPC64", "ppc64le": "GOPPC64", "riscv64": "GORISCV64", "wasm": "GOWASM",
	}
	id := BuildIdentity{
		GoVersion: env["GOVERSION"], GOOS: env["GOOS"], GOARCH: env["GOARCH"], ArchLevel: env[archKey[env["GOARCH"]]],
		CGOEnabled: env["CGO_ENABLED"], BuildTags: tags,
		GoExperiment: env["GOEXPERIMENT"], GoFIPS140: env["GOFIPS140"], GoDebug: env["GODEBUG"],
		GoFlagsDigest: digest([]byte(env["GOFLAGS"])), UnsafeGoFlag: unsafeGoFlag(env["GOFLAGS"]), GoWorkDigest: "off",
	}
	if id.CGOEnabled == "1" {
		id.CGOFlagsDigest = framedDigest(env["CC"], env["CXX"], env["CGO_CFLAGS"], env["CGO_CPPFLAGS"], env["CGO_CXXFLAGS"], env["CGO_FFLAGS"], env["CGO_LDFLAGS"])
	}
	if path := env["GOWORK"]; path != "" && path != "off" {
		work, err := os.ReadFile(path)
		if err != nil {
			return BuildIdentity{}, err
		}
		sum, err := os.ReadFile(path + ".sum")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return BuildIdentity{}, err
		}
		norm := func(b []byte) string { return strings.ReplaceAll(string(b), "\r\n", "\n") }
		id.GoWorkDigest = framedDigest(norm(work), norm(sum))
	}
	return id, nil
}

// RedactGoFlags removes both the raw environment string and individual
// values that Go or the linker may quote separately in diagnostics.
func RedactGoFlags(s string) string {
	return RedactGoFlagsWithValue(s, os.Getenv("GOFLAGS"))
}

// RedactGoFlagsWithValue sanitizes diagnostics from a child with its own GOFLAGS.
func RedactGoFlagsWithValue(s, flags string) string {
	if flags == "" || s == "" {
		return s
	}
	const marker = "[REDACTED_GOFLAGS]"
	pairs := []string{flags, marker}
	for _, field := range strings.Fields(flags) {
		field = strings.Trim(field, "'\"")
		if field == "" {
			continue
		}
		pairs = append(pairs, field, marker)
		for {
			_, value, ok := strings.Cut(field, "=")
			if !ok || value == "" {
				break
			}
			pairs = append(pairs, value, marker)
			field = value
		}
	}
	return strings.NewReplacer(pairs...).Replace(s)
}

// GoOutput keeps stdout machine-readable and sanitizes stderr before
// forwarding it. Buffer diagnostics so flags split across writes stay hidden.
func GoOutput(cmd *exec.Cmd) ([]byte, error) {
	return GoOutputTo(cmd, os.Stderr)
}

// GoOutputTo sends sanitized diagnostics to stderr.
func GoOutputTo(cmd *exec.Cmd, stderr io.Writer) ([]byte, error) {
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	if diagnostics.Len() > 0 {
		fmt.Fprint(stderr, RedactGoFlags(diagnostics.String()))
	}
	if err != nil && slices.Contains(cmd.Env, "GOWORK=off") {
		err = workspace.Hint(cmd.Dir, err)
	}
	return out, err
}

// GoListBatches leaves room for the executable and flags within Windows'
// command line limit. Import paths need one separating space each.
func GoListBatches(paths []string) [][]string {
	const budget = 16 << 10
	var batches [][]string
	start, size := 0, 0
	for i, path := range paths {
		if i > start && size+len(path)+1 > budget {
			batches = append(batches, paths[start:i])
			start, size = i, 0
		}
		size += len(path) + 1
	}
	if start < len(paths) {
		batches = append(batches, paths[start:])
	}
	return batches
}
