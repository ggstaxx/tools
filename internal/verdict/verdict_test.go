package verdict

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func example(binary string) PassRow {
	r := PassRow{Package: "example.org/m", Tests: []string{"TestT"}, CoveredSymbols: []string{"f.go::F"}, ConeDigest: sum("cone"), BinaryDigest: sum(binary), BuildIdentityDigest: sum("id"), ConfigDigest: sum("cfg"), AnalysisVersion: 1, CapabilityRulesVersion: 1, ExecFlags: ExecFlags{Count: 1, TimeoutMs: DefaultTestTimeout.Milliseconds()}, Origin: "index", RecordedAt: "2026-01-01T00:00:00Z"}
	r.Key = ComputeVerdictKey(r.Trace(), r.BinaryDigest)
	return r
}

func TestVerdictKeyTimeout(t *testing.T) {
	row := example("timeout")
	trace := row.Trace()
	trace.ExecFlags.TimeoutMs = 1
	if row.Key == ComputeVerdictKey(trace, row.BinaryDigest) {
		t.Fatal("timeout missing from key")
	}
}

func TestCone(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	dir := t.TempDir()
	ctx := t.Context()
	files := map[string]string{
		"go.mod":     "module example.org/m\n\ngo 1.24\nrequire example.org/ext v0.0.0\nreplace example.org/ext => ./ext\n",
		"ext/go.mod": "module example.org/ext\ngo 1.24\n",
		"ext/e.go":   "package ext\nconst Y=1\n",
		"dep/c.go":   "package dep\nconst X=1\n",
		"f.go": `package m
import ("example.org/m/dep";"example.org/ext";_ "embed")
//go:embed payload
var data string
var V=first()
func first()int{return second()}
func second()int{return 1}
func F()int{return dep.X+ext.Y}
func H()int{return 2}
func init(){V++}
`,
		"payload":  "a",
		"native.h": "#define ONE 1",
		"f_test.go": `package m
import ("testing";_ "embed")
//go:embed testdata/input
var input string
func helper()int{return 2}
func TestT(t *testing.T){if F()!=helper(){t.Fatal("wrong result")}}
`,
		"testdata/input": "abc",
		"ex_test.go":     "package m_test\nfunc external()int{return 3}\nfunc Example(){\n// Output: yes\n}\nfunc Example_empty(){\n// Output:\n}\n",
	}
	write := func(name, body string) {
		path := filepath.Join(dir, name)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		must(t, os.WriteFile(path, []byte(body), 0600))
	}
	for path, data := range files {
		write(path, data)
	}
	r := example("A")
	id, err := indexfmt.CurrentBuildIdentity(ctx, dir, "", nil)
	must(t, err)
	in := ConeInput{ModRoot: dir, Package: r.Package, BuildIdentity: id, ConfigDigest: r.ConfigDigest, CoveredSymbols: []string{"f.go::#pkginit", "f.go::F"}, AnalysisVersion: 1, CapabilityRulesVersion: 1}
	cone := func() string { t.Helper(); d, err := ComputeConeDigest(ctx, in); must(t, err); return d }
	snapshot := func() string {
		t.Helper()
		d, err := SnapshotModuleFiles(ctx, dir, []string{r.Package, r.Package + "/dep"})
		must(t, err)
		return d
	}
	before := snapshot()
	r.ConeDigest = cone()
	r.BuildIdentityDigest = id.Digest()
	r.CoveredSymbols = in.CoveredSymbols
	r.Key = ComputeVerdictKey(r.Trace(), r.BinaryDigest)
	s := Store{t.TempDir(), ModeReadWrite}
	must(t, s.WritePass(ctx, r))
	check := func(want bool, binary string) {
		t.Helper()
		tr := r.Trace()
		tr.ConeDigest = cone()
		got, err := Probe(ctx, &s, nil, CheckTrust, 0, "", tr, binary)
		must(t, err)
		if got.Skip != want || got.Hit != want {
			t.Fatalf("want hit %v, got %+v", want, got)
		}
	}
	check(true, r.BinaryDigest)
	b := strings.Replace(files["f.go"], "dep.X+ext.Y", "H()+dep.X-ext.Y", 1)
	write("f.go", b)
	check(false, r.BinaryDigest)
	write("f.go", strings.Replace(b, "return 2", "return 0", 1))
	check(false, r.BinaryDigest)
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("wrong result")) {
		t.Fatalf("C should fail: %v %s", err, out)
	}
	write("f.go", files["f.go"])
	check(true, r.BinaryDigest)
	check(false, sum("binary B"))
	for _, edit := range []struct{ path, from, to string }{
		{"ex_test.go", "Output: yes", "Output: no"},
		{"ex_test.go", "Output: yes", "Unordered output: yes"},
		{"ex_test.go", "// Output:\n", "\n"},
		{"dep/c.go", "X=1", "X=2"}, {"ext/e.go", "Y=1", "Y=2"}, {"f_test.go", "return 2", "return 1"}, {"ex_test.go", "return 3", "return 0"}, {"f.go", "return 1", "return 0"}, {"f.go", "V++", "V--"}, {"go.mod", "1.24", "1.25"}, {"payload", "a", "b"}, {"native.h", "#define ONE 1", "#define ONE 2"}, {"testdata/input", "abc", "xyz"},
	} {
		t.Run(edit.path+edit.from, func(t *testing.T) {
			write(edit.path, strings.Replace(files[edit.path], edit.from, edit.to, 1))
			defer write(edit.path, files[edit.path])
			if edit.path == "testdata/input" && snapshot() == before {
				t.Error("test embed missing from snapshot")
			}
			if cone() == r.ConeDigest {
				t.Error("edit failed to invalidate cone")
			}
		})
	}
	write("f.go", strings.Replace(files["f.go"], "return 2", "return 0", 1))
	if cone() != r.ConeDigest || snapshot() == before {
		t.Error("uncovered body must affect only snapshot")
	}
	in.CoveredSymbols = []string{"f.go::Missing"}
	if _, err := ComputeConeDigest(ctx, in); err == nil {
		t.Error("unresolved symbol")
	}
	in.CoveredSymbols = r.CoveredSymbols
	in.BuildIdentity.UnsafeGoFlag = "-overlay"
	if _, err := ComputeConeDigest(ctx, in); err == nil {
		t.Error("overlay")
	}
}

func TestStore(t *testing.T) {
	ctx := t.Context()
	s := Store{t.TempDir(), ModeReadWrite}
	r := example("a")
	path := filepath.Join(t.TempDir(), "bundle")
	must(t, SavePortable(path, "", []PassRow{r}))
	bundle, err := LoadPortable(path)
	must(t, err)
	for _, m := range []struct {
		mode CheckMode
		pct  int
		skip bool
	}{{"", 0, false}, {CheckShadow, 0, false}, {CheckSpot, 100, false}, {CheckSpot, 0, true}, {CheckTrust, 0, true}} {
		got, err := Probe(ctx, &s, bundle, m.mode, m.pct, "", r.Trace(), r.BinaryDigest)
		must(t, err)
		if !got.Hit || got.Skip != m.skip || got.Verify == m.skip {
			t.Fatal(got)
		}
	}
	must(t, s.WritePass(ctx, r))
	if _, _, err := s.Lookup(ctx, r.Key, sum("other")); err == nil {
		t.Fatal("accepted wrong binary")
	}
	revoke := Store{s.Root, ModeRevokeOnly}
	must(t, revoke.Revoke(ctx, r.Key, "failure"))
	if err := s.WritePass(ctx, r); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	pass := filepath.Join(s.Root, "pass", r.Key[:2], r.Key+".json")
	if _, err := os.Stat(pass); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pass not removed")
	}
	data, err := json.Marshal(r)
	must(t, err)
	must(t, os.WriteFile(pass, data, 0600))
	for i := range 2 {
		bundle, err = LoadPortable(path)
		must(t, err)
		got, err := Probe(ctx, &s, bundle, CheckTrust, 0, "", r.Trace(), r.BinaryDigest)
		must(t, err)
		if !got.Revoked || got.Hit || got.Skip {
			t.Fatal(i, got)
		}
		s.prune(ctx, 0)
	}
	if _, err := os.Stat(pass); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pass not pruned")
	}
	rev := filepath.Join(s.Root, "revoked", r.Key[:2], r.Key+".revoked")
	must(t, os.Remove(rev))
	must(t, os.Mkdir(rev, 0700))
	if got, err := Probe(ctx, &s, bundle, CheckTrust, 0, "", r.Trace(), r.BinaryDigest); err == nil || got.Skip {
		t.Fatal("tombstone read error")
	}
	if err := s.Revoke(ctx, r.Key, "failure"); err == nil {
		t.Fatal("tombstone write error")
	}
}

func TestCatalogAndEligibility(t *testing.T) {
	ctx := t.Context()
	s := Store{t.TempDir(), ModeReadWrite}
	tr := example("a").Trace()
	for i := range 12 {
		tr.ConeDigest = sum(fmt.Sprint(i))
		must(t, s.RecordTrace(ctx, tr))
	}
	must(t, s.RecordTrace(ctx, tr))
	got, err := s.LoadTraces(ctx, tr.Package, tr.Tests)
	must(t, err)
	if len(got) != 8 || got[0].ConeDigest != tr.ConeDigest || got[7].ConeDigest != sum("4") {
		t.Fatal(got)
	}
	c := indexfmt.Cohort{CacheEligible: true, Tier: capability.TierPure, Tests: tr.Tests}
	cfg := config.Default()
	for _, f := range []ExecFlags{tr.ExecFlags, {Count: 1}, {Count: 1, TimeoutMs: 1}, {Count: 2, TimeoutMs: tr.ExecFlags.TimeoutMs}, {Count: 1, Race: true, TimeoutMs: tr.ExecFlags.TimeoutMs}, {Count: 1, Short: true, TimeoutMs: tr.ExecFlags.TimeoutMs}} {
		if ok, _ := CheckEligibility(cfg, tr.Package, tr.Package, c, f); ok != (f == tr.ExecFlags) {
			t.Fatal(f)
		}
	}
	for _, rule := range []string{"deps: {assets: [{match: [input], packages: [.] }]}", "deps: {binaries: {cmd/x: [.]}}", "tests: {always_all: [.]}", "tests: {uncertain: [TestT]}"} {
		cfg, err := config.DecodeBytes([]byte("version: 1\n" + rule + "\n"))
		must(t, err)
		if ok, _ := CheckEligibility(cfg, tr.Package, tr.Package, c, tr.ExecFlags); ok {
			t.Fatal(rule)
		}
	}
}

func gzipBytes(t testing.TB, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(data)
	must(t, err)
	must(t, w.Close())
	return buf.Bytes()
}

func TestPortable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "in")
	out := filepath.Join(dir, "out")
	a, b := example("a"), example("b")
	must(t, SavePortable(path, "", []PassRow{b, a, b}))
	bundle, err := LoadPortable(path)
	must(t, err)
	if len(bundle.Rows) != 2 || bundle.Rows[0].Key >= bundle.Rows[1].Key {
		t.Fatal(bundle)
	}
	jsonBytes, err := json.Marshal(bundle)
	must(t, err)
	raw, err := os.ReadFile(path)
	must(t, err)
	corrupt := slices.Clone(raw)
	corrupt[len(raw)-8] ^= 1
	for _, bad := range [][]byte{corrupt, raw[:len(raw)-1], slices.Concat(raw, raw), slices.Concat(raw, []byte("x")), gzipBytes(t, bytes.Replace(jsonBytes, []byte(`"count":1`), []byte(`"count":1,"count":1`), 1))} {
		must(t, os.WriteFile(out, bad, 0600))
		if _, err := LoadPortable(out); err == nil {
			t.Fatal("accepted invalid gzip/JSON")
		}
	}
	conflict := a
	conflict.DurationMs++
	if err := SavePortable(out, "", []PassRow{a, conflict}); err == nil {
		t.Fatal("conflict")
	}
	for _, bad := range [][]PassRow{{bundle.Rows[1], bundle.Rows[0]}, {a, a}, {a, conflict}} {
		copy := *bundle
		copy.Rows = bad
		copy.EnvelopeSHA256, err = envelope(bad)
		must(t, err)
		data, err := json.Marshal(copy)
		must(t, err)
		must(t, os.WriteFile(out, gzipBytes(t, data), 0600))
		if _, err := LoadPortable(out); err == nil {
			t.Fatal("accepted invalid order")
		}
	}
	for _, name := range []string{path, "", "\x00", dir} {
		if err := SavePortable(name, path, nil); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	alias := filepath.Join(dir, "link")
	if err := os.Link(path, alias); err == nil {
		if err := SavePortable(alias, path, nil); err == nil {
			t.Fatal("hardlink")
		}
		must(t, os.Remove(alias))
	}
	if err := os.Symlink(path, alias); err == nil {
		if _, err := LoadPortable(alias); err == nil {
			t.Fatal("symlink read")
		}
		if err := SavePortable(alias, "", nil); err == nil {
			t.Fatal("symlink write")
		}
	}
}

func TestConcurrentRevocation(t *testing.T) {
	ctx := t.Context()
	s := Store{t.TempDir(), ModeReadWrite}
	r := example("binary")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				if err := s.WritePass(ctx, r); err != nil && !errors.Is(err, ErrRevoked) {
					t.Error(err)
				}
			case 1:
				if err := s.Revoke(ctx, r.Key, "failure"); err != nil {
					t.Error(err)
				}
			case 2:
				if _, _, err := s.Lookup(ctx, r.Key, r.BinaryDigest); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	row, blocked, err := s.Lookup(ctx, r.Key, r.BinaryDigest)
	must(t, err)
	if !blocked || row != nil {
		t.Fatal("lost revocation")
	}
}

func FuzzDecodePortableVerdicts(f *testing.F) {
	rows := []PassRow{example("a")}
	sum, err := envelope(rows)
	must(f, err)
	body, err := json.Marshal(PortableBundle{SchemaVersion, FormatVersion, KeyDomain, rows, sum})
	must(f, err)
	f.Add(body)
	f.Add(gzipBytes(f, body))
	f.Add([]byte("{}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		// Preserve valid gzip checksums for mutations of the JSON seed.
		if !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			data = gzipBytes(t, data)
		}
		path := filepath.Join(t.TempDir(), "bundle")
		must(t, os.WriteFile(path, data, 0600))
		b, err := LoadPortable(path)
		if err != nil {
			return
		}
		sum, err := envelope(b.Rows)
		must(t, err)
		if sum != b.EnvelopeSHA256 {
			t.Fatal("accepted invalid envelope")
		}
	})
}

func TestRulesV1ProbeMiss(t *testing.T) {
	ctx := t.Context()
	row := example("rules-v1")
	if row.CapabilityRulesVersion != 1 || indexfmt.CurrentCapabilityRulesVersion != 2 {
		t.Fatal("expected v1 fixture and v2 current rules")
	}
	for _, source := range []string{"local", "portable"} {
		t.Run(source, func(t *testing.T) {
			store := Store{Root: t.TempDir(), Mode: ModeReadWrite}
			var bundle *PortableBundle
			if source == "local" {
				must(t, store.RecordTrace(ctx, row.Trace()))
				must(t, store.WritePass(ctx, row))
			} else {
				path := filepath.Join(t.TempDir(), "bundle.gz")
				must(t, SavePortable(path, "", []PassRow{row}))
				var err error
				bundle, err = LoadPortable(path)
				must(t, err)
			}
			// Hold even the cone and binary digests constant to isolate key versioning.
			trace := row.Trace()
			old, err := Probe(ctx, &store, bundle, CheckTrust, 0, "", trace, row.BinaryDigest)
			must(t, err)
			if !old.Hit || !old.Skip {
				t.Fatalf("v1 fixture missed: %+v", old)
			}
			trace.CapabilityRulesVersion = indexfmt.CurrentCapabilityRulesVersion
			got, err := Probe(ctx, &store, bundle, CheckTrust, 0, "", trace, row.BinaryDigest)
			must(t, err)
			if got.Hit || got.Skip || !got.Verify || got.Key == old.Key {
				t.Fatalf("v1 pass reused: %+v", got)
			}
		})
	}
}
