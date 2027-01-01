// Package verdict implements experimental, pass-only verifying traces.
package verdict

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/printer"
	"go/token"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

const (
	DefaultTestTimeout = 10 * time.Minute
	SchemaVersion      = 1
	FormatVersion      = 1
	ConeDomain         = "ggstaxx.tools.verdict.cone.v1"
	// Separate catalogs and portable bundles from traces without a timeout.
	KeyDomain          = "ggstaxx.tools.verdict.key.v2"
	VerdictSpotDomain  = "ggstaxx.tools.verdict.spot.v1"
	MaxTracesPerCohort = 8
)

type ExecFlags struct {
	TimeoutMs int64 `json:"timeout_ms"`
	Count     int   `json:"count"`
	Short     bool  `json:"short"`
	Race      bool  `json:"race"`
}

func (f ExecFlags) eligible() bool {
	return f == (ExecFlags{Count: 1, TimeoutMs: DefaultTestTimeout.Milliseconds()})
}

type Trace struct {
	Package                string    `json:"package"`
	Tests                  []string  `json:"tests"`
	CoveredSymbols         []string  `json:"covered_symbols"`
	ConeDigest             string    `json:"cone_digest"`
	BuildIdentityDigest    string    `json:"build_identity_digest"`
	ConfigDigest           string    `json:"config_digest"`
	AnalysisVersion        int       `json:"analysis_version"`
	CapabilityRulesVersion int       `json:"capability_rules_version"`
	ExecFlags              ExecFlags `json:"exec_flags"`
	Origin                 string    `json:"origin"`
}

type PassRow struct {
	Key                    string    `json:"key"`
	Package                string    `json:"package"`
	Tests                  []string  `json:"tests"`
	CoveredSymbols         []string  `json:"covered_symbols"`
	ConeDigest             string    `json:"cone_digest"`
	BinaryDigest           string    `json:"binary_digest"`
	BuildIdentityDigest    string    `json:"build_identity_digest"`
	ConfigDigest           string    `json:"config_digest"`
	AnalysisVersion        int       `json:"analysis_version"`
	CapabilityRulesVersion int       `json:"capability_rules_version"`
	ExecFlags              ExecFlags `json:"exec_flags"`
	Origin                 string    `json:"origin"`
	DurationMs             float64   `json:"duration_ms"`
	RecordedAt             string    `json:"recorded_at"`
}

func (r PassRow) Trace() Trace {
	return Trace{
		Package: r.Package, Tests: r.Tests, CoveredSymbols: r.CoveredSymbols,
		ConeDigest: r.ConeDigest, BuildIdentityDigest: r.BuildIdentityDigest, ConfigDigest: r.ConfigDigest,
		AnalysisVersion: r.AnalysisVersion, CapabilityRulesVersion: r.CapabilityRulesVersion,
		ExecFlags: r.ExecFlags, Origin: r.Origin,
	}
}

type digest struct{ hash.Hash }

func start(domain string) digest {
	h := digest{sha256.New()}
	h.add(domain)
	return h
}

func (h digest) add(values ...string) {
	for _, s := range values {
		fmt.Fprintf(h, "%d:", len(s))
		io.WriteString(h.Hash, s)
	}
}
func (h digest) list(values []string) { h.add(strconv.Itoa(len(values))); h.add(sorted(values)...) }
func (h digest) hex() string          { return fmt.Sprintf("%x", h.Sum(nil)) }
func sorted(values []string) []string {
	v := slices.Clone(values)
	slices.Sort(v)
	return v
}

func ComputeVerdictKey(t Trace, binaryDigest string) string {
	h := start(KeyDomain)
	h.add(t.Package)
	h.list(t.Tests)
	h.list(t.CoveredSymbols)
	h.add(t.ConeDigest, binaryDigest, t.BuildIdentityDigest, t.ConfigDigest)
	h.add(strconv.Itoa(t.AnalysisVersion), strconv.Itoa(t.CapabilityRulesVersion))
	h.add(strconv.Itoa(t.ExecFlags.Count), strconv.FormatBool(t.ExecFlags.Short), strconv.FormatBool(t.ExecFlags.Race), strconv.FormatInt(t.ExecFlags.TimeoutMs, 10))
	return h.hex()
}

func IsVerdictSpotSelected(seed, key string, percent int) bool {
	sum := sha256.Sum256([]byte(VerdictSpotDomain + "\x00" + seed + "\x00" + key))
	return percent > 0 && binary.BigEndian.Uint64(sum[:8])%100 < uint64(percent)
}

func HashBinary(binPath string) (string, error) {
	f, err := os.Open(binPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// ConeInput uses current build/config values and the ORIGINAL trace's symbols.
// Package is an import path. Symbol paths are relative to ModRoot.
type ConeInput struct {
	ModRoot, Package                        string
	CoveredSymbols                          []string
	BuildIdentity                           indexfmt.BuildIdentity
	ConfigDigest                            string
	AnalysisVersion, CapabilityRulesVersion int
}

type module struct {
	Path, Version, Sum, Dir string
	Main                    bool
	Replace                 *module
}
type listed struct {
	ImportPath, Dir, ForTest                                                             string
	Standard                                                                             bool
	Module                                                                               *module
	GoFiles, CgoFiles, TestGoFiles, XTestGoFiles                                         []string
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles                                          []string
	CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles, SwigFiles, SwigCXXFiles, SysoFiles []string
}

func list(ctx context.Context, root, tags string, packages []string, deps bool) ([]listed, error) {
	// -test is necessary even without -deps: plain go list omits resolved
	// TestEmbedFiles and XTestEmbedFiles from the package record.
	args := []string{"list", "-json", "-test"}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	if deps {
		args = append(args, "-deps")
	}
	args = append(args, "--")
	cmd := exec.CommandContext(ctx, "go", append(args, packages...)...)
	cmd.Dir = root
	workspace.From(ctx).Configure(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list verdict inputs: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var result []listed
	for dec.More() {
		var p listed
		if err := dec.Decode(&p); err != nil {
			return nil, err
		}
		if p.Standard {
			continue
		}
		// Ignore the generated test main. The original target lists both
		// internal and external test sources, including their embed files.
		if strings.HasSuffix(p.ImportPath, ".test") && len(p.GoFiles) == 1 && filepath.IsAbs(p.GoFiles[0]) {
			continue
		}
		if p.ForTest != "" {
			base, _, _ := strings.Cut(p.ImportPath, " [")
			if !deps || base == p.ForTest || base == p.ForTest+"_test" {
				continue
			}
		}
		if p.Dir == "" || p.Module == nil {
			return nil, fmt.Errorf("missing module for %s", p.ImportPath)
		}
		result = append(result, p)
	}
	slices.SortFunc(result, func(a, b listed) int { return strings.Compare(a.ImportPath, b.ImportPath) })
	return result, nil
}

func (p listed) native(tests bool) []string {
	files := slices.Concat(p.EmbedFiles, p.CFiles, p.CXXFiles, p.MFiles, p.HFiles, p.FFiles, p.SFiles, p.SwigFiles, p.SwigCXXFiles, p.SysoFiles)
	if tests {
		files = append(files, p.TestEmbedFiles...)
		files = append(files, p.XTestEmbedFiles...)
	}
	return files
}

// Include even inactive native/source files for mutable dependencies and
// snapshots. Enumerating the directory also catches additions and renames.
func (p listed) raw() ([]string, error) {
	files := slices.Concat(p.native(true), p.GoFiles, p.CgoFiles, p.TestGoFiles, p.XTestGoFiles)
	entries, err := os.ReadDir(p.Dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".go", ".s", ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".m", ".f", ".f90", ".for", ".swig", ".swigcxx", ".syso", ".inc":
			files = append(files, e.Name())
		}
	}
	return files, nil
}

func (h digest) files(ctx context.Context, dir string, names []string) error {
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid input path %q", name)
		}
		sum, err := HashBinary(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		h.add("raw", filepath.ToSlash(name), sum)
	}
	return nil
}

// SnapshotModuleFiles snapshots linked main-module import paths. Supply the
// build tags when indexing a tagged lane, so go list resolves its embeds.
func SnapshotModuleFiles(ctx context.Context, modRoot string, linkedMainPkgs []string, tags ...string) (string, error) {
	if len(linkedMainPkgs) == 0 {
		return "", fmt.Errorf("no linked packages")
	}
	var pkgs []listed
	for _, batch := range indexfmt.GoListBatches(linkedMainPkgs) {
		part, err := list(ctx, modRoot, strings.Join(tags, ","), batch, false)
		if err != nil {
			return "", err
		}
		pkgs = append(pkgs, part...)
	}
	slices.SortFunc(pkgs, func(a, b listed) int { return strings.Compare(a.ImportPath, b.ImportPath) })
	h := start("ggstaxx.tools.verdict.snapshot.v1")
	if len(pkgs) != len(linkedMainPkgs) {
		return "", fmt.Errorf("incomplete snapshot")
	}
	for _, p := range pkgs {
		if !p.Module.Main {
			return "", fmt.Errorf("not a main package: %s", p.ImportPath)
		}
		h.add("pkg", p.ImportPath)
		files, err := p.raw()
		if err != nil {
			return "", err
		}
		if err := h.files(ctx, p.Dir, files); err != nil {
			return "", err
		}
	}
	return h.hex(), nil
}

func ComputeConeDigest(ctx context.Context, in ConeInput) (string, error) {
	id := in.BuildIdentity
	if id.HasUnsafeGoFlags() || id.GoVersion == "" || id.GOOS == "" || id.GOARCH == "" || !validDigest(in.ConfigDigest) || in.ModRoot == "" || in.Package == "" || len(in.CoveredSymbols) == 0 {
		return "", fmt.Errorf("unsafe or incomplete cone input")
	}
	root, err := filepath.Abs(in.ModRoot)
	if err != nil {
		return "", err
	}
	pkgs, err := list(ctx, root, id.BuildTags, []string{in.Package}, true)
	if err != nil {
		return "", err
	}
	h := start(ConeDomain)
	h.add(id.Digest(), in.ConfigDigest, strconv.Itoa(in.AnalysisVersion), strconv.Itoa(in.CapabilityRulesVersion))
	// Conservatively include the entire module file, including grouped godebug.
	if err = h.files(ctx, root, []string{"go.mod"}); err != nil {
		return "", err
	}
	pending := map[string]bool{}
	for _, sym := range in.CoveredSymbols {
		pending[sym] = true
	}
	h.list(in.CoveredSymbols)
	found := false
	for _, p := range pkgs {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		h.add("pkg", p.ImportPath)
		own := p.ImportPath == in.Package
		m := p.Module
		main := m.Main && filepath.Clean(m.Dir) == root
		if own && !main {
			return "", fmt.Errorf("target outside main module")
		}
		found = found || own
		if main {
			if err = h.source(root, p, own, pending); err != nil {
				return "", err
			}
			if err = h.files(ctx, p.Dir, p.native(own)); err != nil {
				return "", err
			}
			if id.GoWorkDigest == "" || id.GoWorkDigest == "off" {
				continue
			}
		} else {
			h.add("module", m.Path, m.Version, m.Sum)
			if m.Replace != nil {
				m = m.Replace
				h.add("replace", m.Path, m.Version, m.Sum)
			}
			if m.Version != "" && m.Sum != "" && !strings.Contains(filepath.ToSlash(p.Dir), "/vendor/") && (id.GoWorkDigest == "" || id.GoWorkDigest == "off") {
				continue
			}
		}
		raw, err := p.raw()
		if err != nil {
			return "", err
		}
		if err = h.files(ctx, p.Dir, raw); err != nil {
			return "", err
		}
	}
	if !found {
		return "", fmt.Errorf("missing target %s", in.Package)
	}
	for sym := range pending {
		return "", fmt.Errorf("unresolved symbol %q", sym)
	}
	return h.hex(), nil
}

func (h digest) source(root string, p listed, own bool, pending map[string]bool) error {
	names := slices.Concat(p.GoFiles, p.CgoFiles)
	if own {
		names = append(names, p.TestGoFiles...)
		names = append(names, p.XTestGoFiles...)
	}
	slices.Sort(names)
	files := map[string]*ast.File{}
	var paths []string
	for _, name := range names {
		path := filepath.Join(p.Dir, name)
		rel, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("invalid source %s", path)
		}
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), rel, data, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		h.add("source", rel, f.Name.Name)
		// Bind directives to their declaration/spec as well as their text.
		// Moving //go:embed between two variables must invalidate the cone.
		var boundaries []token.Pos
		for _, d := range f.Decls {
			boundaries = append(boundaries, d.Pos())
			if g, ok := d.(*ast.GenDecl); ok {
				for _, spec := range g.Specs {
					boundaries = append(boundaries, spec.Pos())
				}
			}
		}
		for _, group := range f.Comments {
			for _, c := range group.List {
				if strings.HasPrefix(c.Text, "//go:") || strings.HasPrefix(c.Text, "//line ") || strings.HasPrefix(c.Text, "/*line ") || slices.Contains(p.CgoFiles, name) {
					i, _ := slices.BinarySearch(boundaries, c.Pos())
					h.add("directive", strconv.Itoa(i), c.Text)
				}
			}
		}
		if strings.HasSuffix(name, "_test.go") {
			// Expected output is executable test data, even when explicitly empty.
			for _, ex := range doc.Examples(f) {
				h.add("example", ex.Name, strconv.Itoa(ex.Order), strconv.FormatBool(ex.EmptyOutput), strconv.FormatBool(ex.Unordered), ex.Output)
			}
		}
		// Parse without comments so nested fields and specs have no attached docs.
		f, err = parser.ParseFile(token.NewFileSet(), rel, data, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files[rel] = f
		paths = append(paths, rel)
	}
	closure, err := indexfmt.VarInitClosure(files)
	if err != nil {
		return err
	}
	for _, path := range paths {
		f := files[path]
		h.add("decls", path)
		delete(pending, path+"::#pkginit")
		if strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "_xtest.go") {
			if err = h.node(f); err != nil {
				return err
			}
		}
		var imports []string
		for _, spec := range f.Imports {
			alias := ""
			if spec.Name != nil {
				alias = spec.Name.Name
			}
			imports = append(imports, alias+" "+spec.Path.Value)
		}
		h.list(imports)
		for _, d := range f.Decls {
			if g, ok := d.(*ast.GenDecl); ok && g.Tok != token.IMPORT {
				if err = h.node(d); err != nil {
					return err
				}
			}
		}
		functions, err := indexfmt.Functions(path, f)
		if err != nil {
			return err
		}
		for _, fn := range functions {
			decl := *fn.Decl
			if !pending[fn.Key] && !closure[fn.Key] && decl.Name.Name != "init" {
				decl.Body = nil
			}
			delete(pending, fn.Key)
			h.add("func", fn.Key)
			if err = h.node(&decl); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h digest) node(node ast.Node) error {
	var b bytes.Buffer
	if err := printer.Fprint(&b, token.NewFileSet(), node); err != nil {
		return err
	}
	h.add("ast", b.String())
	return nil
}
