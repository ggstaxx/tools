package indexfmt

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/capability"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func validIndex() *Index {
	return &Index{Scope: "single",
		AnalysisVersion: CurrentAnalysisVersion, CapabilityRulesVersion: CurrentCapabilityRulesVersion,
		SchemaVersion: SchemaVersion, SymbolKeyVersion: CurrentSymbolKeyVersion, BaseCommit: "abc", ModulePath: "m",
		CoverPkg: "./...", CoverMode: "count", MaxCohortTests: 10, Shards: []string{"a"}, Packages: []string{"m/pkg"},
		PkgAllTests: map[string][]string{"0": {"TestA", "TestB"}},
		Cohorts:     []Cohort{{Tests: []string{"TestA"}}, {ID: 1, Tests: []string{"TestB"}}},
		Symbols:     map[string][]int{"sym": {0, 1}},
	}
}

func TestValidateIndex(t *testing.T) {
	for name, mutate := range map[string]func(*Index){
		"schema":       func(i *Index) { i.SchemaVersion-- },
		"positional":   func(i *Index) { i.SymbolKeyVersion = 1 },
		"key":          func(i *Index) { i.SymbolKeyVersion++ },
		"analysis":     func(i *Index) { i.AnalysisVersion++ },
		"rules":        func(i *Index) { i.CapabilityRulesVersion++ },
		"commit":       func(i *Index) { i.BaseCommit = "" },
		"module":       func(i *Index) { i.ModulePath = "" },
		"policy":       func(i *Index) { i.MaxCohortTests++ },
		"cover":        func(i *Index) { i.CoverPkg = "." },
		"mode":         func(i *Index) { i.CoverMode = "set" },
		"shard":        func(i *Index) { i.Shards = []string{"a", "a"} },
		"package":      func(i *Index) { i.Packages = append(i.Packages, "m/pkg"); i.PkgAllTests["1"] = nil },
		"overlap":      func(i *Index) { i.UnindexedPackages = i.Packages },
		"missing":      func(i *Index) { delete(i.PkgAllTests, "0") },
		"missing test": func(i *Index) { i.PkgAllTests["0"] = append(i.PkgAllTests["0"], "TestC") },
		"duplicate":    func(i *Index) { i.Cohorts[1].Tests = i.Cohorts[0].Tests },
		"empty":        func(i *Index) { i.Cohorts[1].Tests = nil },
		"id":           func(i *Index) { i.Cohorts[1].ID = 2 },
		"pid":          func(i *Index) { i.Cohorts[1].PkgID = -1 },
		"no rules":     func(i *Index) { i.CapabilityRulesVersion = 0 },
		"invalid tier": func(i *Index) { i.Cohorts[0].Tier = "other" },
		"uncertain eligible": func(i *Index) {
			c := &i.Cohorts[0]
			c.Uncertain = true
			c.CacheEligible = true
			c.Tier = capability.TierPure
		},
		"tier":      func(i *Index) { i.Cohorts[0].CacheEligible = true },
		"unordered": func(i *Index) { i.Symbols["sym"] = []int{1, 0} },
		"repeated":  func(i *Index) { i.Symbols["sym"] = []int{0, 0} },
		"range":     func(i *Index) { i.Symbols["sym"] = []int{2} },
	} {
		idx := validIndex()
		mutate(idx)
		if ValidateIndex(idx, ValidateOptions{CoverPkg: "./...", MaxCohortTests: 10}) == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestHomunPartition(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		n := t.Draw("tests", gen.IntRange(1, 50))
		idx := validIndex()
		idx.Cohorts = nil
		idx.Symbols = map[string][]int{}
		idx.PkgAllTests["0"] = nil
		for id := range n {
			name := "Test" + strconv.Itoa(id)
			idx.Cohorts = append(idx.Cohorts, Cohort{ID: id, Tests: []string{name}})
			idx.PkgAllTests["0"] = append(idx.PkgAllTests["0"], name)
		}
		if err := ValidateIndex(idx, ValidateOptions{}); err != nil {
			t.Fatal(err)
		}
		lost := t.Draw("lost", gen.IntRange(0, n-1))
		idx.Cohorts[lost].Tests[0] = "TestUnknown"
		if ValidateIndex(idx, ValidateOptions{}) == nil {
			t.Fatal("accepted substitution")
		}
	}, homun.WithChecks(50))
}

func TestIndexStream(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.gz")
	idx := validIndex()
	if err := WriteIndex(path, idx); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadIndex(path); err != nil || !reflect.DeepEqual(got, idx) {
		t.Fatalf("roundtrip %v %v", got, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(idx)
	if !bytes.Contains(body, []byte(`"tier":""`)) {
		t.Fatal("unknown tier omitted")
	}
	if _, err := decodeIndex(bytes.NewReader(body), int64(len(body)-1)); err == nil {
		t.Fatal("accepted over-limit JSON")
	}
	var extra bytes.Buffer
	gz := gzip.NewWriter(&extra)
	gz.Write([]byte("{}"))
	gz.Close()
	corrupt := bytes.Clone(data)
	corrupt[len(data)-8] ^= 1
	for _, bad := range [][]byte{corrupt, data[:len(data)-1], append(data, extra.Bytes()...)} {
		if err := os.WriteFile(path, bad, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadIndex(path); err == nil {
			t.Fatal("accepted corrupt or trailing data")
		}
	}
}

func TestBuildIdentity(t *testing.T) {
	env := map[string]string{"GOARCH": "mips64le", "GOMIPS64": "softfloat", "CGO_ENABLED": "0", "GOFLAGS": "-ldflags=secret"}
	get := func() BuildIdentity {
		t.Helper()
		id, err := identityFromEnv(env, " demo ")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := get()
	if a.ArchLevel != "softfloat" || a.BuildTags != " demo " || a.CGOFlagsDigest != "" || a.GoWorkDigest != "off" {
		t.Fatal(a)
	}
	env["CC"] = "ab"
	env["CXX"] = "c"
	if get() != a {
		t.Fatal("disabled cgo changed identity")
	}
	env["CGO_ENABLED"] = "1"
	b := get()
	env["CC"], env["CXX"] = "a", "bc"
	if get().CGOFlagsDigest == b.CGOFlagsDigest {
		t.Fatal("unframed flags")
	}
	for _, flag := range []string{"-overlay", "-modfile", "-toolexec", "-pgo"} {
		env["GOFLAGS"] = flag + "=secret"
		id := get()
		if !id.HasUnsafeGoFlags() || id.Digest() == a.Digest() || strings.Contains(id.Diff(a), "secret") || strings.Contains(id.Diff(a), "GOARCH") {
			t.Fatal("unsafe flags or diagnostic")
		}
	}
	path := filepath.Join(t.TempDir(), "go.work")
	env["GOWORK"] = path
	if err := os.WriteFile(path, []byte("go 1.27\nuse .\n"), 0600); err != nil {
		t.Fatal(err)
	}
	work := get()
	if err := os.WriteFile(path, []byte("go 1.27\r\nuse .\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if work.GoWorkDigest != get().GoWorkDigest {
		t.Fatal("CRLF line endings changed GoWorkDigest")
	}
	if err := os.WriteFile(path+".sum", []byte("sum\n"), 0600); err != nil {
		t.Fatal(err)
	}
	withSum := get()
	if work.GoWorkDigest == withSum.GoWorkDigest {
		t.Fatal("workspace checksum ignored")
	}
	if err := os.WriteFile(path+".sum", []byte("sum\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if withSum.GoWorkDigest != get().GoWorkDigest {
		t.Fatal("CRLF line endings changed GoWorkDigest sum")
	}
}

func TestTierOrder(t *testing.T) {
	for i, tier := range []capability.Tier{capability.TierPure, capability.TierTargetPure, capability.TierSandboxed, capability.TierNonDet, capability.TierHostEffectful, capability.TierUnknown} {
		if !tier.Valid() || tier.Rank() != i+1 || tier.Cacheable() != (i < 3) || capability.Worst(tier, capability.TierPure) != tier {
			t.Fatal(tier)
		}
	}
}

func TestExactBuildTags(t *testing.T) {
	a, err := identityFromEnv(nil, "netgo,sample")
	if err != nil {
		t.Fatal(err)
	}
	b, err := identityFromEnv(nil, "netgo,sample ")
	if err != nil {
		t.Fatal(err)
	}
	if a == b || a.Digest() == b.Digest() || b.BuildTags != "netgo,sample " {
		t.Fatal("lost trailing build tag space")
	}
}

func assertDecodedIndex(t *testing.T, idx *Index) {
	t.Helper()
	if idx == nil || idx.Symbols == nil || len(idx.PkgAllTests) != len(idx.Packages) {
		t.Fatal("missing index, symbols, or package test lists")
	}
	for symbol, ids := range idx.Symbols {
		prev := -1
		for _, id := range ids {
			if id <= prev || id >= len(idx.Cohorts) {
				t.Fatalf("invalid cohort ID %d for %q", id, symbol)
			}
			prev = id
		}
	}
	seen := make([]map[string]bool, len(idx.Packages))
	for id, c := range idx.Cohorts {
		if c.ID != id || c.PkgID < 0 || c.PkgID >= len(seen) || len(c.Tests) == 0 {
			t.Fatalf("invalid cohort %d", id)
		}
		if seen[c.PkgID] == nil {
			seen[c.PkgID] = make(map[string]bool)
		}
		for _, name := range c.Tests {
			if name == "" || seen[c.PkgID][name] {
				t.Fatalf("empty or repeated test %q in cohort %d", name, id)
			}
			seen[c.PkgID][name] = true
		}
	}
	for pid, tests := range seen {
		names, ok := idx.PkgAllTests[strconv.Itoa(pid)]
		if !ok || len(names) != len(tests) {
			t.Fatalf("incomplete test partition for package %d", pid)
		}
		for _, name := range names {
			if !tests[name] {
				t.Fatalf("missing or repeated test %q for package %d", name, pid)
			}
			delete(tests, name)
		}
	}
}

func FuzzDecodeIndex(f *testing.F) {
	body, err := json.Marshal(validIndex())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(body)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(body); err != nil {
		f.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		f.Fatal(err)
	}
	f.Add(buf.Bytes())
	f.Add([]byte("{}"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		// Mutate JSON directly as well as exercising gzip framing and checksums.
		var input io.Reader = bytes.NewReader(data)
		if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			r, err := gzip.NewReader(input)
			if err != nil {
				return
			}
			defer r.Close()
			input = r
		}
		if idx, err := decodeIndex(input, 1<<20); err == nil {
			assertDecodedIndex(t, idx)
		}
	})
}

func TestConcurrentWriteIndex(t *testing.T) {
	dir := t.TempDir()
	idx := validIndex()
	errs := make(chan error, 8)
	for i := range cap(errs) {
		target := filepath.Join(dir, "index-"+strconv.Itoa(i)+".gz")
		go func() { errs <- WriteIndex(target, idx) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for i := range cap(errs) {
		if _, err := ReadIndex(filepath.Join(dir, "index-"+strconv.Itoa(i)+".gz")); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != cap(errs) {
		t.Fatal(entries, err)
	}
	// Windows MoveFileEx rejects lockless concurrent renames onto the exact same target;
	// callers hold an OS sibling lock around same-target publication.
	if runtime.GOOS == "windows" {
		return
	}
	sameDir := t.TempDir()
	path := filepath.Join(sameDir, "index.gz")
	for range cap(errs) {
		go func() { errs <- WriteIndex(path, idx) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadIndex(path); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(sameDir); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}
