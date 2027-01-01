package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/config"
	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
	"github.com/ggstaxx/tools/internal/worktree"
)

// FileChange represents one entry from `git diff -z --name-status --no-renames`.
type FileChange struct {
	Status string
	Path   string
}

// parseNameStatusZ parses NUL-delimited `git diff -z --name-status --no-renames` output.
func parseNameStatusZ(data []byte) ([]FileChange, error) {
	if len(data) == 0 {
		return nil, nil
	}
	parts := bytes.Split(data, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	var out []FileChange
	for i := 0; i < len(parts); {
		status := string(parts[i])
		if status == "" {
			return nil, fmt.Errorf("empty git status token at index %d", i)
		}
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(parts) {
				return nil, fmt.Errorf("truncated rename/copy record for status %q", status)
			}
			p1, p2 := string(parts[i]), string(parts[i+1])
			if p1 == "" || p2 == "" {
				return nil, fmt.Errorf("empty path in rename/copy record for status %q", status)
			}
			out = append(out, FileChange{Status: "D", Path: p1}, FileChange{Status: "A", Path: p2})
			i += 2
			continue
		}
		if i >= len(parts) {
			return nil, fmt.Errorf("missing path after status %q", status)
		}
		p := string(parts[i])
		if p == "" {
			return nil, fmt.Errorf("empty path after status %q", status)
		}
		out = append(out, FileChange{Status: status, Path: p})
		i++
	}
	return out, nil
}

// GoDiffResult classifies the difference between base and head versions of a Go file.
type GoDiffResult struct {
	Isolated       bool
	AddedDecls     []string
	Reordered      bool
	Reason         string
	ChangedFuncs   []string
	ChangedHelpers []string // isolated test helper bodies, never runnable names
	AddedTests     []string
	RemovedTests   []string
	AddedFuncs     []string // new functions nothing unchanged can refer to
	RemovedFuncs   []string // functions gone from this file
	TestOnly       bool
}

// importSpec is one import; name is "" unless the import is named.
type importSpec struct {
	name, path string
}

// importJudge returns why an import change is not isolated, or "".
type importJudge func(base, head []importSpec) string

// classifyGoFileChange compares two versions of a file, treating any import
// change as not isolated.
func classifyGoFileChange(baseSrc, headSrc []byte, relPath string) GoDiffResult {
	return classifyGoFileChangeWith(baseSrc, headSrc, relPath, nil)
}

// classifyGoFileChangeWith compares baseSrc and headSrc of relPath using Go
// ASTs. It proves whether the edit is confined to function and method bodies
// (or, for *_test.go, to Test/Fuzz/Example functions) plus new or deleted
// functions and standalone declarations that unchanged code cannot refer to.
// Any other declaration,
// directive, build-tag, embed, init, method set, or signature change returns
// Isolated=false. judge decides about import changes; nil rejects them all.
//
// A function in RemovedFuncs may live on in another file of the package, where
// unchanged callers now reach it: callers must compare removed and added names
// across the package.
func classifyGoFileChangeWith(baseSrc, headSrc []byte, relPath string, judge importJudge) GoDiffResult {
	isTest := strings.HasSuffix(relPath, "_test.go")
	reject := func(reason string) GoDiffResult {
		return GoDiffResult{Isolated: false, Reason: reason, TestOnly: isTest}
	}

	base, err := parseGoVersion(relPath, baseSrc, isTest)
	if err != nil {
		return reject(fmt.Sprintf("parse base %s: %v", relPath, err))
	}
	head, err := parseGoVersion(relPath, headSrc, isTest)
	if err != nil {
		return reject(fmt.Sprintf("parse head %s: %v", relPath, err))
	}

	if base.file.Name.Name != head.file.Name.Name {
		return reject("package name changed")
	}
	if !slices.Equal(base.comments, head.comments) {
		return reject("semantic directive/build/embed/output comment changed")
	}
	if bi, hi := fileImports(base.file), fileImports(head.file); !slices.Equal(bi, hi) {
		if judge == nil || slices.Contains(bi, importSpec{path: "C"}) != slices.Contains(hi, importSpec{path: "C"}) {
			return reject("imports changed")
		}
		if reason := judge(bi, hi); reason != "" {
			return reject(reason)
		}
	}
	added, ok := addedDeclarations(base.file, head.file)
	if !ok {
		return reject("type/const/var declaration changed")
	}

	baseFuncs, err := extractFuncEntries(base.file, relPath)
	if err != nil {
		return reject(err.Error())
	}
	headFuncs, err := extractFuncEntries(head.file, relPath)
	if err != nil {
		return reject(err.Error())
	}

	var result GoDiffResult
	if isTest {
		result = classifyTestFuncs(baseFuncs, headFuncs)
		if len(result.ChangedHelpers) > 0 && (len(added) > 0 || !slices.Equal(fileImports(base.file), fileImports(head.file))) {
			return reject("test helper changed with declarations or imports")
		}
		result.Reordered = !slices.EqualFunc(baseFuncs, headFuncs, func(a, b funcEntry) bool { return a.symbolKey == b.symbolKey })
	} else {
		result = classifyProdFuncs(baseFuncs, headFuncs)
	}
	for _, name := range added {
		if slices.Contains(result.RemovedFuncs, name) {
			return reject("declaration replaced: " + name)
		}
	}
	result.AddedDecls = added
	return result
}

// goVersion is one parsed version of a file: its syntax without comments, and
// the comments that carry meaning.
type goVersion struct {
	file     *ast.File
	comments []string
}

func parseGoVersion(relPath string, src []byte, isTest bool) (goVersion, error) {
	commented, err := parser.ParseFile(token.NewFileSet(), relPath, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return goVersion{}, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relPath, src, parser.SkipObjectResolution)
	if err != nil {
		return goVersion{}, err
	}
	// Both parses use a fresh FileSet, so positions agree between them.
	return goVersion{file: file, comments: extractSemanticComments(file, commented, isTest)}, nil
}

// isPredeclared reports whether name is a predeclared identifier, which a
// package-level declaration or import of that name would shadow.
func isPredeclared(name string) bool {
	return types.Universe.Lookup(name) != nil
}

type funcEntry struct {
	name           string
	sig            string
	body           string
	symbolKey      string
	isInit         bool
	isMethod       bool
	hasBody        bool
	standaloneTest bool
}

// movable reports whether adding or deleting the function cannot change what
// unchanged code does: code naming it must be edited too, or it would not have
// compiled on one side. Methods can satisfy interfaces, predeclared names
// shadow, and bodyless functions are implemented elsewhere.
func (f funcEntry) movable() bool {
	return !f.isMethod && f.hasBody && !isPredeclared(f.name) && f.name != "main" && f.name != "TestMain"
}

func classifyProdFuncs(baseFuncs, headFuncs []funcEntry) GoDiffResult {
	baseBySig := make(map[string]funcEntry, len(baseFuncs))
	baseNames := make(map[string]struct{}, len(baseFuncs))
	var baseInits, headInits []funcEntry
	for _, bf := range baseFuncs {
		if bf.isInit {
			baseInits = append(baseInits, bf)
			continue
		}
		if _, dup := baseBySig[bf.sig]; dup {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature"}
		}
		baseBySig[bf.sig] = bf
		if !bf.isMethod {
			baseNames[bf.name] = struct{}{}
		}
	}
	for _, hf := range headFuncs {
		if hf.isInit {
			headInits = append(headInits, hf)
		}
	}
	if len(baseInits) != len(headInits) {
		return GoDiffResult{Isolated: false, Reason: "init() added or removed"}
	}
	for i := range baseInits {
		if baseInits[i].body != headInits[i].body {
			return GoDiffResult{Isolated: false, Reason: "init() body changed"}
		}
	}

	var changed, added, removed []string
	seen := make(map[string]struct{}, len(baseBySig))
	for _, hf := range headFuncs {
		if hf.isInit {
			continue
		}
		bf, ok := baseBySig[hf.sig]
		if !ok {
			if _, sameName := baseNames[hf.name]; sameName && !hf.isMethod {
				return GoDiffResult{Isolated: false, Reason: "function signature changed: " + hf.name}
			}
			if !hf.movable() {
				return GoDiffResult{Isolated: false, Reason: "function or method added: " + hf.name}
			}
			added = append(added, hf.name)
			continue
		}
		if _, dup := seen[hf.sig]; dup {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature in head"}
		}
		seen[hf.sig] = struct{}{}
		if bf.body != hf.body {
			changed = append(changed, bf.symbolKey)
		}
	}
	for _, sig := range slices.Sorted(maps.Keys(baseBySig)) {
		bf := baseBySig[sig]
		if _, ok := seen[sig]; ok {
			continue
		}
		if !bf.movable() {
			return GoDiffResult{Isolated: false, Reason: "function or method removed: " + bf.name}
		}
		removed = append(removed, bf.name)
	}
	slices.Sort(changed)
	slices.Sort(added)
	slices.Sort(removed)
	return GoDiffResult{
		Isolated:     true,
		ChangedFuncs: changed,
		AddedFuncs:   added,
		RemovedFuncs: removed,
	}
}

// Reject test-like names with unrecognized signatures as well. They
// might be discovered by cmd/go even though we cannot classify them.
func (f funcEntry) testHelper() bool {
	return f.hasBody && !f.isMethod && !f.isInit && f.name != "_" &&
		!hasGoTestPrefix(f.name, "Test") && !hasGoTestPrefix(f.name, "Benchmark") &&
		!hasGoTestPrefix(f.name, "Fuzz") && !strings.HasPrefix(f.name, "Example")
}

func classifyTestFuncs(baseFuncs, headFuncs []funcEntry) GoDiffResult {
	baseBySig := make(map[string]funcEntry, len(baseFuncs))
	var baseInits, headInits []funcEntry
	for _, bf := range baseFuncs {
		if bf.isInit {
			baseInits = append(baseInits, bf)
			continue
		}
		if _, dup := baseBySig[bf.sig]; dup {
			return GoDiffResult{Isolated: false, Reason: "duplicate function signature in test file", TestOnly: true}
		}
		baseBySig[bf.sig] = bf
	}
	for _, hf := range headFuncs {
		if hf.isInit {
			headInits = append(headInits, hf)
		}
	}
	if len(baseInits) != len(headInits) {
		return GoDiffResult{Isolated: false, Reason: "init() changed in test file", TestOnly: true}
	}
	for i := range baseInits {
		if baseInits[i].body != headInits[i].body {
			return GoDiffResult{Isolated: false, Reason: "init() body changed in test file", TestOnly: true}
		}
	}

	seen := make(map[string]struct{}, len(baseBySig))
	var changedTests, changedHelpers []string
	var addedTests, addedFuncs []string
	baseNames := make(map[string]struct{}, len(baseFuncs))
	for _, bf := range baseFuncs {
		if !bf.isMethod {
			baseNames[bf.name] = struct{}{}
		}
	}

	for _, hf := range headFuncs {
		if hf.isInit {
			continue
		}
		bf, existed := baseBySig[hf.sig]
		if !existed {
			if hf.standaloneTest {
				addedTests = append(addedTests, hf.name)
				continue
			}
			if _, sameName := baseNames[hf.name]; !sameName && hf.movable() {
				addedFuncs = append(addedFuncs, hf.name)
				continue
			}
			return GoDiffResult{Isolated: false, Reason: "test helper or TestMain added/changed: " + hf.name, TestOnly: true}
		}
		seen[hf.sig] = struct{}{}
		if bf.body != hf.body {
			if hf.testHelper() && bf.hasBody {
				changedHelpers = append(changedHelpers, hf.name)
				continue
			}
			if !hf.standaloneTest {
				return GoDiffResult{Isolated: false, Reason: "shared test helper or TestMain body changed: " + hf.name, TestOnly: true}
			}
			changedTests = append(changedTests, hf.name)
		}
	}
	var removedTests []string
	for _, sig := range slices.Sorted(maps.Keys(baseBySig)) {
		bf := baseBySig[sig]
		if _, ok := seen[sig]; ok {
			continue
		}
		if !bf.standaloneTest {
			return GoDiffResult{Isolated: false, Reason: "test helper or TestMain removed: " + bf.name, TestOnly: true}
		}
		removedTests = append(removedTests, bf.name)
	}

	slices.Sort(changedHelpers)
	slices.Sort(changedTests)
	slices.Sort(addedTests)
	slices.Sort(removedTests)
	slices.Sort(addedFuncs)
	return GoDiffResult{
		Isolated:       true,
		ChangedFuncs:   changedTests,
		ChangedHelpers: changedHelpers,
		AddedTests:     addedTests,
		RemovedTests:   removedTests,
		AddedFuncs:     addedFuncs,
		TestOnly:       true,
	}
}

func isStandaloneTestDecl(fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return false
	}
	if fn.Type.TypeParams != nil && len(fn.Type.TypeParams.List) > 0 {
		return false
	}
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 {
		return false
	}
	name := fn.Name.Name
	if name == "TestMain" {
		return false
	}
	switch {
	case hasGoTestPrefix(name, "Test"):
		return hasSinglePointerParam(fn.Type.Params, "T")
	case hasGoTestPrefix(name, "Fuzz"):
		return hasSinglePointerParam(fn.Type.Params, "F")
	case strings.HasPrefix(name, "Example"):
		return fn.Type.Params == nil || len(fn.Type.Params.List) == 0
	default:
		return false
	}
}

// hasGoTestPrefix matches cmd/go's isTest rule: name starts with prefix and
// the rune immediately following prefix (if any) is not a lowercase letter.
func hasGoTestPrefix(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func hasSinglePointerParam(params *ast.FieldList, typeName string) bool {
	if params == nil || len(params.List) != 1 {
		return false
	}
	f := params.List[0]
	if len(f.Names) > 1 {
		return false
	}
	star, ok := f.Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return sel.Sel.Name == typeName
}

type declAnchor struct {
	specs []ast.Spec
	pos   token.Pos
	end   token.Pos
	label string
}

func buildDeclAnchors(file *ast.File) []declAnchor {
	anchors := make([]declAnchor, 0, len(file.Decls))
	for _, decl := range file.Decls {
		var label string
		var specs []ast.Spec
		switch d := decl.(type) {
		case *ast.FuncDecl:
			sigDecl := &ast.FuncDecl{Recv: d.Recv, Name: d.Name, Type: d.Type}
			label = "func:" + canonicalNode(sigDecl)
		case *ast.GenDecl:
			label = "decl:" + canonicalNode(d)
			if d.Lparen.IsValid() {
				specs = d.Specs
			}
		default:
			label = "other"
		}
		anchors = append(anchors, declAnchor{specs: specs, pos: decl.Pos(), end: decl.End(), label: label})
	}
	return anchors
}

func anchorForPos(anchors []declAnchor, pos token.Pos) string {
	for _, a := range anchors {
		if pos >= a.pos && pos <= a.end {
			// A directive between grouped specs applies to the next spec.
			for i, spec := range a.specs {
				if pos < spec.Pos() {
					return fmt.Sprintf("before-spec:%d:%s", i, a.label)
				}
				if pos <= spec.End() {
					return fmt.Sprintf("in-spec:%d:%s", i, a.label)
				}
			}
			return "in:" + a.label
		}
		if pos < a.pos {
			return "before:" + a.label
		}
	}
	return "eof"
}

func isDirectiveComment(t string) bool {
	return strings.HasPrefix(t, "//go:") ||
		strings.HasPrefix(t, "// +build") ||
		strings.HasPrefix(t, "//+build") ||
		strings.HasPrefix(t, "//line ") ||
		strings.HasPrefix(t, "/*line ") ||
		strings.HasPrefix(t, "//export ") ||
		strings.Contains(t, "#cgo")
}

func isExampleOutputHeader(t string) bool {
	var body string
	switch {
	case strings.HasPrefix(t, "//"):
		body = strings.TrimSpace(t[2:])
	case strings.HasPrefix(t, "/*"):
		body = strings.TrimSpace(t[2:])
	default:
		return false
	}
	lower := strings.ToLower(body)
	return strings.HasPrefix(lower, "output:") || strings.HasPrefix(lower, "unordered output:")
}

// extractSemanticComments lists comments that change what a file means, each
// bound to the declaration it belongs to. commented is file with its comments.
func extractSemanticComments(file, commented *ast.File, isTest bool) []string {
	anchors := buildDeclAnchors(file)
	var out []string
	for _, decl := range commented.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gd.Specs {
			// The comment above import "C" is C source code.
			if is := spec.(*ast.ImportSpec); is.Path.Value == `"C"` {
				for _, doc := range []*ast.CommentGroup{gd.Doc, is.Doc} {
					if doc != nil {
						for _, c := range doc.List {
							out = append(out, "cgo|"+c.Text)
						}
					}
				}
			}
		}
	}
	for _, cg := range commented.Comments {
		for i, c := range cg.List {
			t := strings.TrimSpace(c.Text)
			switch {
			case isDirectiveComment(t):
				out = append(out, anchorForPos(anchors, c.Pos())+"|"+t)
			case isTest && isExampleOutputHeader(t):
				// Capture the entire output comment block (including continuation
				// lines) and bind it to its enclosing Example declaration.
				lines := make([]string, 0, len(cg.List)-i)
				for _, rest := range cg.List[i:] {
					lines = append(lines, strings.TrimSpace(rest.Text))
				}
				out = append(out, anchorForPos(anchors, c.Pos())+"|example_output|"+strings.Join(lines, "\n"))
				goto nextGroup
			}
		}
	nextGroup:
	}
	return out
}

func fileImports(file *ast.File) []importSpec {
	var out []importSpec
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			p = imp.Path.Value
		}
		spec := importSpec{path: p}
		if imp.Name != nil {
			spec.name = imp.Name.Name
		}
		out = append(out, spec)
	}
	slices.SortFunc(out, func(a, b importSpec) int {
		return cmp.Or(strings.Compare(a.path, b.path), strings.Compare(a.name, b.name))
	})
	return out
}

// Preserve order and contents of every existing declaration, including
// grouped constants and variable initializers.
func addedDeclarations(base, head *ast.File) ([]string, bool) {
	var old, added []string
	for _, d := range base.Decls {
		if g, ok := d.(*ast.GenDecl); ok && g.Tok != token.IMPORT {
			old = append(old, canonicalNode(g))
		}
	}
	for _, d := range head.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok == token.IMPORT {
			continue
		}
		if len(old) > 0 && canonicalNode(g) == old[0] {
			old = old[1:]
			continue
		}
		if g.Lparen.IsValid() || len(g.Specs) != 1 {
			return nil, false
		}
		var name string
		switch x := g.Specs[0].(type) {
		case *ast.TypeSpec:
			if x.Assign.IsValid() {
				return nil, false
			}
			name = x.Name.Name
		case *ast.ValueSpec:
			if g.Tok != token.CONST || len(x.Names) != 1 || len(x.Values) != 1 {
				return nil, false
			}
			if _, ok := x.Values[0].(*ast.BasicLit); !ok {
				return nil, false
			}
			name = x.Names[0].Name
		default:
			return nil, false
		}
		if name == "_" || ast.IsExported(name) || isPredeclared(name) || slices.Contains(added, name) {
			return nil, false
		}
		added = append(added, name)
	}
	return added, len(old) == 0
}

func extractFuncEntries(file *ast.File, relPath string) ([]funcEntry, error) {
	entries, err := indexfmt.Functions(relPath, file)
	if err != nil {
		return nil, err
	}
	var out []funcEntry
	for _, entry := range entries {
		fn := entry.Decl
		sigDecl := &ast.FuncDecl{
			Recv: fn.Recv,
			Name: fn.Name,
			Type: fn.Type,
		}
		sig := canonicalNode(sigDecl)
		body := ""
		if fn.Body != nil {
			body = canonicalNode(fn.Body)
		}
		out = append(out, funcEntry{
			name:           fn.Name.Name,
			sig:            sig,
			body:           body,
			symbolKey:      entry.Key,
			isInit:         fn.Recv == nil && fn.Name.Name == "init",
			isMethod:       fn.Recv != nil,
			hasBody:        fn.Body != nil,
			standaloneTest: isStandaloneTestDecl(fn),
		})
	}
	return out, nil
}

// canonicalNode prints a comment-free node without its original positions, so
// line breaks and comments around the code never count as a difference.
func canonicalNode(node any) string {
	var buf bytes.Buffer
	_ = printer.Fprint(&buf, token.NewFileSet(), node)
	return buf.String()
}

func isTestSymbolReferencedElsewhere(testFileSources map[string][]byte, editedTests []string) bool {
	if len(editedTests) == 0 {
		return false
	}
	targets := make(map[string]struct{}, len(editedTests))
	for _, t := range editedTests {
		targets[t] = struct{}{}
	}
	fset := token.NewFileSet()
	for name, src := range testFileSources {
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			return true
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				enclosing := d.Name.Name
				referenced := false
				ast.Inspect(d.Body, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					if _, match := targets[id.Name]; match && (d.Recv != nil || id.Name != enclosing) {
						referenced = true
						return false
					}
					return true
				})
				if referenced {
					return true
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR && d.Tok != token.CONST {
					continue
				}
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, val := range vs.Values {
						referenced := false
						ast.Inspect(val, func(n ast.Node) bool {
							id, ok := n.(*ast.Ident)
							if !ok {
								return true
							}
							if _, match := targets[id.Name]; match {
								referenced = true
								return false
							}
							return true
						})
						if referenced {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

type pkgGraphNode struct {
	RelDir          string
	ForTest         string
	Name            string
	ImportPath      string   `json:"ImportPath"`
	Dir             string   `json:"Dir"`
	TestGoFiles     []string `json:"TestGoFiles"`
	XTestGoFiles    []string `json:"XTestGoFiles"`
	Imports         []string `json:"Imports"`
	TestImports     []string `json:"TestImports"`
	XTestImports    []string `json:"XTestImports"`
	EmbedFiles      []string `json:"EmbedFiles"`
	TestEmbedFiles  []string `json:"TestEmbedFiles"`
	XTestEmbedFiles []string `json:"XTestEmbedFiles"`
}

type pkgGraph struct {
	work       *workspace.Workspace
	modPath    string
	modRel     string
	nodes      map[string]*pkgGraphNode
	revDeps    map[string]map[string]struct{}
	embedOwner map[string]map[string]struct{}
}

func loadPkgGraph(ctx context.Context, diagnostics io.Writer, modDir, modPath, modRel, tags string, cfg *config.Config) (*pkgGraph, error) {
	root := modDir
	for _, part := range strings.Split(modRel, "/") {
		if part != "" && part != "." {
			root = filepath.Dir(root)
		}
	}
	var bins []string
	for _, bc := range cfg.BinaryConsumers() {
		bin := config.ResolvePkgSpec(modPath, bc.Binary)
		rel := strings.TrimPrefix(strings.TrimPrefix(bin, modPath), "/")
		if w := workspace.From(ctx); w != nil {
			rel = w.Dir(bin)
			if rel == "" {
				return nil, fmt.Errorf("binary %q outside workspace", bin)
			}
		}
		fi, err := os.Stat(filepath.Join(modDir, filepath.FromSlash(rel)))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if err == nil && fi.IsDir() {
			bins = append(bins, bin)
		}
	}
	return listPkgGraph(ctx, diagnostics, root, modDir, modPath, modRel, tags, bins)
}

func listPkgGraph(ctx context.Context, diagnostics io.Writer, root, modDir, modPath, modRel, tags string, bins []string) (*pkgGraph, error) {
	root, err := worktree.CheckoutRoot(root)
	if err != nil {
		return nil, err
	}
	args := []string{"list", "-test", "-json=ImportPath,Name,ForTest,Dir,TestGoFiles,XTestGoFiles,Imports,TestImports,XTestImports,EmbedFiles,TestEmbedFiles,XTestEmbedFiles"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	var nodes []pkgGraphNode
	w := workspace.From(ctx)
	seen := map[string]bool{}
	for _, batch := range indexfmt.GoListBatches(append(w.Patterns([]string{"./..."}), bins...)) {
		countList(ctx)
		cmd := exec.CommandContext(ctx, "go", append(args, batch...)...)
		cmd.Dir = modDir
		workspace.From(ctx).Configure(cmd)
		out, err := indexfmt.GoOutputTo(cmd, diagnostics)
		if err != nil {
			return nil, fmt.Errorf("go list -test package graph: %w", err)
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
			var n pkgGraphNode
			if err := dec.Decode(&n); err != nil {
				return nil, err
			}
			if n.ForTest != "" {
				continue
			}
			n.RelDir = worktree.ResolvedRel(root, n.Dir)
			// A real command can itself have a path ending in ".test".
			// Only the synthetic main's ID differs from its source directory.
			expected := path.Join(".", modRel, strings.TrimPrefix(n.ImportPath, modPath))
			if w != nil {
				expected = w.Dir(n.ImportPath)
			}
			if n.Name == "main" && strings.HasSuffix(n.ImportPath, ".test") && n.RelDir != expected {
				continue
			}
			if n.RelDir == "" {
				return nil, fmt.Errorf("package %s outside checkout", n.ImportPath)
			}
			if err := w.CheckPackage(n.ImportPath, n.Dir); err != nil {
				return nil, err
			}
			if !seen[n.ImportPath] {
				nodes = append(nodes, n)
				seen[n.ImportPath] = true
			}
		}
	}
	g := buildPkgGraphWithModRel(modPath, modRel, nodes)
	g.work = w
	return g, nil
}

func (g *pkgGraph) knownPackages() []string {
	if g == nil {
		return nil
	}
	out := make([]string, 0, len(g.nodes))
	for p := range g.nodes {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func buildPkgGraph(modPath string, nodes []pkgGraphNode) *pkgGraph {
	return buildPkgGraphWithModRel(modPath, "", nodes)
}

func buildPkgGraphWithModRel(modPath, modRel string, nodes []pkgGraphNode) *pkgGraph {
	g := &pkgGraph{
		modPath:    modPath,
		modRel:     modRel,
		nodes:      make(map[string]*pkgGraphNode, len(nodes)),
		revDeps:    make(map[string]map[string]struct{}, len(nodes)),
		embedOwner: make(map[string]map[string]struct{}),
	}
	g.mergeNodes(nodes)
	return g
}

func (g *pkgGraph) mergeNodes(nodes []pkgGraphNode) {
	for i := range nodes {
		n := nodes[i]
		g.nodes[n.ImportPath] = &n
		addEdges := func(deps []string) {
			for _, dep := range deps {
				if dep == n.ImportPath {
					continue
				}
				m := g.revDeps[dep]
				if m == nil {
					m = make(map[string]struct{})
					g.revDeps[dep] = m
				}
				m[n.ImportPath] = struct{}{}
			}
		}
		addEdges(n.Imports)
		addEdges(n.TestImports)
		addEdges(n.XTestImports)

		pkgRel := n.RelDir
		if pkgRel == "" {
			pkgRel = path.Join(g.modRel, strings.TrimPrefix(n.ImportPath, g.modPath))
		}
		addEmbeds := func(files []string) {
			for _, ef := range files {
				repoRel := path.Join(pkgRel, ef)
				m := g.embedOwner[repoRel]
				if m == nil {
					m = make(map[string]struct{})
					g.embedOwner[repoRel] = m
				}
				m[n.ImportPath] = struct{}{}
			}
		}
		addEmbeds(n.EmbedFiles)
		addEmbeds(n.TestEmbedFiles)
		addEmbeds(n.XTestEmbedFiles)
	}
}

func (g *pkgGraph) union(other *pkgGraph) {
	if other == nil {
		return
	}
	for k, n := range other.nodes {
		if _, exists := g.nodes[k]; !exists {
			g.nodes[k] = n
		}
	}
	for dep, importers := range other.revDeps {
		m := g.revDeps[dep]
		if m == nil {
			m = make(map[string]struct{})
			g.revDeps[dep] = m
		}
		for imp := range importers {
			m[imp] = struct{}{}
		}
	}
	for ef, owners := range other.embedOwner {
		m := g.embedOwner[ef]
		if m == nil {
			m = make(map[string]struct{})
			g.embedOwner[ef] = m
		}
		for owner := range owners {
			m[owner] = struct{}{}
		}
	}
}

func (g *pkgGraph) transitiveReverseClosure(seeds []string) []string {
	return slices.Sorted(maps.Keys(g.reverseDistances(seeds)))
}

func (g *pkgGraph) reverseDistances(seeds []string) map[string]int {
	distances := map[string]int{}
	var queue []string
	for _, pkg := range seeds {
		if _, ok := distances[pkg]; !ok && pkg != "" {
			distances[pkg] = 0
			queue = append(queue, pkg)
		}
	}
	for len(queue) > 0 {
		pkg := queue[0]
		queue = queue[1:]
		for imp := range g.revDeps[pkg] {
			if _, ok := distances[imp]; !ok {
				distances[imp] = distances[pkg] + 1
				queue = append(queue, imp)
			}
		}
	}
	return distances
}

func (g *pkgGraph) transitiveForwardDeps(rootPkg string) map[string]struct{} {
	visited := make(map[string]struct{})
	queue := []string{rootPkg}
	visited[rootPkg] = struct{}{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		n := g.nodes[cur]
		if n == nil {
			continue
		}
		for _, dep := range n.Imports {
			if _, ok := visited[dep]; !ok {
				visited[dep] = struct{}{}
				queue = append(queue, dep)
			}
		}
	}
	return visited
}
