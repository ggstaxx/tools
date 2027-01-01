package main

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestEnvAndToolchainDrift(t *testing.T) {
	classes := map[string]string{}
	for class, keys := range map[string]string{
		"test_fixture":   "RETRY_MARKER PROBE_MODE PATH",
		"exec_only":      "GGSTAXX_VERDICT_DIR GGSTAXX_NO_VERDICT_CACHE",
		"build_identity": "GOVERSION GOOS GOARCH CGO_ENABLED GOEXPERIMENT GOFIPS140 GODEBUG GOFLAGS GOWORK",
		"arch_level":     "GOAMD64 GOARM64 GO386 GOARM GOMIPS GOMIPS64 GOPPC64 GORISCV64 GOWASM",
		"cgo_flag":       "CC CXX CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_FFLAGS CGO_LDFLAGS",
		"non_semantic": `AR GCCGO GO111MODULE GOAUTH GOBIN GOCACHE GOCACHEPROG GOENV GOEXE GOGCCFLAGS
 GOHOSTARCH GOHOSTOS GOINSECURE GOMOD GOMODCACHE GONOPROXY GONOSUMDB GOPACKAGESDRIVER GOPATH
 GOPRIVATE GOPROXY GOROOT GOSUMDB GOTELEMETRY GOTELEMETRYDIR GOTMPDIR GOTOOLCHAIN GOTOOLDIR
 GOVCS PKG_CONFIG GOCOVERDIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES`,
	} {
		for _, k := range strings.Fields(keys) {
			if classes[k] != "" {
				t.Fatalf("duplicate environment classification %s", k)
			}
			classes[k] = class
		}
	}
	check := func(where, key string) {
		if classes[key] == "" {
			t.Errorf("%s: unclassified or unresolved environment key %q", where, key)
		}
	}
	data, err := exec.Command("go", "env", "-json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatal(err)
	}
	for k := range env {
		check("go env", k)
	}
	for _, dir := range []string{"cmd/testimpact", "cmd/testfast", "internal/indexfmt", "internal/config", "internal/worktree", "internal/runner", "internal/workspace", "internal/typeload", "internal/capability", "internal/verdict"} {
		paths, err := filepath.Glob(filepath.Join("../..", dir, "*.go"))
		if err != nil || len(paths) == 0 {
			t.Fatalf("scan %s: %v", dir, err)
		}
		for _, path := range paths {
			fs := token.NewFileSet()
			f, err := parser.ParseFile(fs, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			auditEnvFile(t, fs, f, check)
		}
	}
}

// envArgs follows literal constants and slice initializers. Empty strings
// represent dynamic expressions so unknown keys cannot silently disappear.
func envArgs(e ast.Expr, depth int) []string {
	if depth > 20 {
		return []string{""}
	}
	next := func(e ast.Expr) []string { return envArgs(e, depth+1) }
	var args []string
	switch x := e.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(x.Value)
		return []string{s}
	case *ast.Ident:
		if x.Obj != nil {
			switch d := x.Obj.Decl.(type) {
			case *ast.ValueSpec:
				for i, n := range d.Names {
					if n.Name == x.Name && i < len(d.Values) {
						return next(d.Values[i])
					}
				}
			case *ast.AssignStmt:
				for i, n := range d.Lhs {
					if i < len(d.Rhs) && identName(n) == x.Name {
						return next(d.Rhs[i])
					}
				}
			}
		}
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			left, right := next(x.X), next(x.Y)
			if len(left) == 1 && len(right) == 1 {
				if strings.Contains(left[0], "=") {
					return left
				}
				if left[0] != "" && right[0] != "" {
					return []string{left[0] + right[0]}
				}
			}
		}
	case *ast.CompositeLit:
		for _, v := range x.Elts {
			args = append(args, next(v)...)
		}
		return args
	case *ast.CallExpr:
		if identName(x.Fun) == "SingleModeEnv" {
			return []string{"GOWORK=off"}
		}
		if identName(x.Fun) == "append" {
			for _, v := range x.Args {
				args = append(args, next(v)...)
			}
			return args
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Environ" || identName(sel.X) == "workspace" && sel.Sel.Name == "SingleModeEnv" || (sel.Sel.Name == "Env" || sel.Sel.Name == "TestEnv") && identName(sel.X) == "w") {
			return nil
		}
	}
	return []string{""}
}

func identName(e ast.Expr) string {
	if id, ok := e.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

func auditEnvFile(t *testing.T, fs *token.FileSet, f *ast.File, check func(string, string)) {
	// Track slice extensions as well as the original declaration.
	extensions := map[*ast.Object][]ast.Expr{}
	ast.Inspect(f, func(n ast.Node) bool {
		a, ok := n.(*ast.AssignStmt)
		if !ok || len(a.Rhs) != 1 || len(a.Lhs) != 1 || a.Tok != token.ASSIGN {
			return true
		}
		id, ok := a.Lhs[0].(*ast.Ident)
		if !ok || id.Obj == nil {
			return true
		}
		if c, ok := a.Rhs[0].(*ast.CallExpr); ok && identName(c.Fun) == "append" {
			extensions[id.Obj] = append(extensions[id.Obj], c.Args[1:]...)
		} else {
			extensions[id.Obj] = append(extensions[id.Obj], a.Rhs[0])
		}
		return true
	})
	resolve := func(e ast.Expr) []string {
		vals := envArgs(e, 0)
		if id, ok := e.(*ast.Ident); ok {
			for _, v := range extensions[id.Obj] {
				vals = append(vals, envArgs(v, 0)...)
			}
		}
		return vals
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			return true
		}
		pos := fs.Position(n.Pos())
		where := pos.String()
		switch x := n.(type) {
		case *ast.CallExpr:
			name := identName(x.Fun)
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				name = sel.Sel.Name
			}
			switch name {
			case "getenv", "Getenv", "LookupEnv", "setEnvVar":
				i := 0
				if name == "setEnvVar" {
					i = 1
				}
				if i >= len(x.Args) {
					t.Errorf("%s unresolved %s", where, name)
					return true
				}
				for _, k := range resolve(x.Args[i]) {
					check(where, k)
				}
			case "command", "Command", "CommandContext":
				if filepath.Base(pos.Filename) == "workspace.go" && len(x.Args) > 3 && identName(x.Args[2]) == "kind" {
					return true
				}
				args := x.Args
				if name == "command" || name == "CommandContext" {
					args = args[1:]
				}
				if len(args) == 0 {
					return true
				}
				tool := resolve(args[0])
				if len(tool) == 1 && tool[0] != "" && tool[0] != "go" {
					return true
				}
				var words []string
				for _, a := range args[1:] {
					words = append(words, resolve(a)...)
				}
				if len(tool) != 1 || tool[0] == "" {
					// No dynamic executable is currently allowlisted to query env.
					for _, word := range words {
						if word == "env" {
							check(where, "")
							break
						}
					}
					return true
				}
				for len(words) > 0 && strings.HasPrefix(words[0], "-") {
					flag := words[0]
					words = words[1:]
					if (flag == "-C" || flag == "--C") && len(words) > 0 {
						words = words[1:]
					}
				}
				if len(words) > 0 && words[0] == "env" {
					for _, k := range words[1:] {
						if !strings.HasPrefix(k, "-") {
							check(where, k)
						}
					}
				} else if len(words) > 0 && words[0] == "" {
					t.Errorf("%s unresolved go subcommand", where)
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Env" {
					continue
				}
				if i >= len(x.Rhs) {
					t.Errorf("%s unresolved Env assignment", where)
					continue
				}
				rhs := x.Rhs[i]
				// Forwarded worktree slices and the caller-supplied runner environment.
				if filepath.Base(pos.Filename) == "run.go" {
					if c, ok := rhs.(*ast.CallExpr); ok {
						if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Env" {
							continue
						}
					}
				}
				if filepath.Base(pos.Filename) == "identity.go" && identName(rhs) == "env" {
					continue
				}

				if src, ok := rhs.(*ast.SelectorExpr); ok {
					key := filepath.Base(pos.Filename) + ":" + identName(src.X) + "." + src.Sel.Name
					if key == "run.go:o.Env" || key == "load.go:req.Env" || key == "changes.go:v.gitEnv" || key == "worktree.go:s.Env" || key == "worktree_test.go:s.Env" {
						continue
					}
				}
				if c, ok := rhs.(*ast.CallExpr); ok && identName(c.Fun) == "setEnvVar" {
					rhs = c.Args[0]
				}
				for _, v := range resolve(rhs) {
					key, _, _ := strings.Cut(v, "=")
					check(where, key)
				}
			}
		}
		return true
	})
}

func TestDriftBinaryConsumer(t *testing.T) {
	data, err := os.ReadFile("../../.github/testtools.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := newDemoRepo(t, map[string]string{
		"go.mod":                       "module ex.test/m\n\ngo 1.25\n",
		".github/testtools.yaml":       string(data),
		"cmd/testfast/main.go":         "package main\nfunc main() {}\n",
		"cmd/testimpact/drift_test.go": "package main\nimport \"testing\"\nfunc TestEnvAndToolchainDrift(t *testing.T) {}\n",
		"internal/config/config.go":    "package config\n",
		"other/other_test.go":          "package other\nimport \"testing\"\nfunc TestOther(t *testing.T) {}\n",
	})
	r.write(map[string]string{"cmd/testfast/main.go": "package main\nfunc main(){println(1)}\n"})
	r.commit()
	p := r.plan(nil)
	if p.Mode != "impact" || p.Packages["ex.test/m/cmd/testimpact"].Mode != "all" || p.Packages["ex.test/m/other"].Mode != "build_only" || p.PlanDigest != planfmt.ComputePlanDigest(p) || p.BuildIdentityDigest == "" || p.ConfigDigest == "" || p.ModulePath != "ex.test/m" {
		t.Fatalf("unexpected plan %+v", p)
	}
}

func TestDriftScanner(t *testing.T) {
	const source = `package p
 const key = "UNKNOWN"
 func f(dynamic string){
 os.Getenv(key)
 os.LookupEnv(dynamic)
 cmd.Env = append(os.Environ(), "DIRECT="+dynamic)
 cmd.Env = setEnvVar(os.Environ(), "SET", dynamic)
 args:=[]string{"env","-json",key}
 args=append(args,"APPENDED")
 exec.Command("go",args...)
 exec.Command("go","-C",dynamic,"env","UNKNOWN_GLOBAL")
 exec.CommandContext(ctx,dynamic,"env","GOOS")
 }`
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, "fixture.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	auditEnvFile(t, fs, f, func(_ string, k string) { keys = append(keys, k) })
	if strings.Join(keys, ",") != "UNKNOWN,,DIRECT,SET,UNKNOWN,APPENDED,UNKNOWN_GLOBAL," {
		t.Fatalf("scanner collected %q", keys)
	}
}
