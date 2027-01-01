package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ggstaxx/tools/internal/indexfmt"
	"github.com/ggstaxx/tools/internal/workspace"
)

type funcSpan struct {
	key       string
	startLine int
	startCol  int
	endLine   int
	endCol    int
}

type fileSpans struct {
	relPath          string
	hasLineDirective bool
	funcs            []funcSpan
}

// astSpanIndex caches parsed top-level FuncDecl spans for repository Go files.
type astSpanIndex struct {
	work     *workspace.Workspace
	repoRoot string
	mu       sync.Mutex
	files    map[string]*fileSpans
}

func newASTSpanIndex(repoRoot string) *astSpanIndex {
	return &astSpanIndex{
		repoRoot: repoRoot,
		files:    make(map[string]*fileSpans),
	}
}

func (idx *astSpanIndex) load(relPath string) (*fileSpans, error) {
	idx.mu.Lock()
	if fs, ok := idx.files[relPath]; ok {
		idx.mu.Unlock()
		return fs, nil
	}
	idx.mu.Unlock()

	abs := filepath.Join(idx.repoRoot, filepath.FromSlash(relPath))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, abs, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	fs := &fileSpans{relPath: relPath}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//line ") || strings.HasPrefix(c.Text, "/*line ") {
				fs.hasLineDirective = true
			}
		}
	}

	entries, err := indexfmt.Functions(relPath, file)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		fn := entry.Decl
		if fn.Body == nil {
			continue
		}
		startPos := fset.PositionFor(fn.Pos(), false)
		endPos := fset.PositionFor(fn.End(), false)
		fs.funcs = append(fs.funcs, funcSpan{
			key:       entry.Key,
			startLine: startPos.Line,
			startCol:  startPos.Column,
			endLine:   endPos.Line,
			endCol:    endPos.Column,
		})
	}

	idx.mu.Lock()
	idx.files[relPath] = fs
	idx.mu.Unlock()
	return fs, nil
}

func posLessOrEqual(l1, c1, l2, c2 int) bool {
	if l1 != l2 {
		return l1 < l2
	}
	return c1 <= c2
}

func spansOverlap(s1L, s1C, e1L, e1C, s2L, s2C, e2L, e2C int) bool {
	return posLessOrEqual(s1L, s1C, e2L, e2C) && posLessOrEqual(s2L, s2C, e1L, e1C)
}

// parseTextfmtProfile decodes `covdata textfmt` output into canonical enclosing
// declaration keys. Only blocks with count > 0 are included. Any malformed
// record, unmapped module file, or `//line` directive is surfaced in
// uncertainReasons rather than silently dropped.
func parseTextfmtProfile(r io.Reader, modPath string, spans *astSpanIndex) ([]string, []string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("empty coverage profile")
	}
	header := strings.TrimSpace(sc.Text())
	if !strings.HasPrefix(header, "mode: ") {
		return nil, nil, fmt.Errorf("invalid coverage header %q", header)
	}

	modPrefix := modPath + "/"
	hitSet := make(map[string]struct{})
	uncertainSet := make(map[string]struct{})

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 3 {
			uncertainSet["malformed covdata textfmt line"] = struct{}{}
			continue
		}
		count, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			uncertainSet["unparseable coverage count"] = struct{}{}
			continue
		}
		if count <= 0 {
			continue
		}

		loc := fields[0]
		colon := strings.LastIndexByte(loc, ':')
		if colon <= 0 {
			uncertainSet["malformed coverage location"] = struct{}{}
			continue
		}
		fileRef := loc[:colon]
		spanPart := loc[colon+1:]

		relPath := strings.TrimPrefix(fileRef, modPrefix)
		if w := spans.work; w != nil {
			dir := w.Dir(path.Dir(fileRef))
			if dir == "" || path.Clean(fileRef) != fileRef || strings.Contains(fileRef, "\\") {
				uncertainSet["unmapped workspace coverage file "+fileRef] = struct{}{}
				continue
			}
			relPath = path.Join(dir, path.Base(fileRef))
		} else if !strings.HasPrefix(fileRef, modPrefix) {
			continue
		}

		sL, sC, eL, eC, ok := parseBlockSpan(spanPart)
		if !ok {
			uncertainSet["malformed coverage span in "+relPath] = struct{}{}
			continue
		}

		fs, err := spans.load(relPath)
		if err != nil {
			uncertainSet["failed to parse "+relPath] = struct{}{}
			continue
		}
		if fs.hasLineDirective {
			uncertainSet["line directive in "+relPath] = struct{}{}
		}

		matched := false
		for _, fn := range fs.funcs {
			if spansOverlap(fn.startLine, fn.startCol, fn.endLine, fn.endCol, sL, sC, eL, eC) {
				hitSet[fn.key] = struct{}{}
				matched = true
			}
		}
		if !matched {
			hitSet[relPath+"::#pkginit"] = struct{}{}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}

	symbols := make([]string, 0, len(hitSet))
	for k := range hitSet {
		symbols = append(symbols, k)
	}
	slices.Sort(symbols)

	uncertain := make([]string, 0, len(uncertainSet))
	for k := range uncertainSet {
		uncertain = append(uncertain, k)
	}
	slices.Sort(uncertain)
	return symbols, uncertain, nil
}

func parseBlockSpan(span string) (sL, sC, eL, eC int, ok bool) {
	startStr, endStr, found := strings.Cut(span, ",")
	if !found {
		return 0, 0, 0, 0, false
	}
	var ok1, ok2 bool
	sL, sC, ok1 = parseLineCol(startStr)
	eL, eC, ok2 = parseLineCol(endStr)
	return sL, sC, eL, eC, ok1 && ok2
}

func parseLineCol(s string) (int, int, bool) {
	lStr, cStr, found := strings.Cut(s, ".")
	if !found {
		return 0, 0, false
	}
	l, err1 := strconv.Atoi(lStr)
	c, err2 := strconv.Atoi(cStr)
	if err1 != nil || err2 != nil || l <= 0 || c <= 0 {
		return 0, 0, false
	}
	return l, c, true
}

// A line directive can move a block outside the module before textfmt
// filtering. Screen even files for which no coverage record survives.
func screenLineDirectives(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(src, []byte("line ")) {
			return nil
		}
		var sc scanner.Scanner
		sc.Init(token.NewFileSet().AddFile(path, -1, len(src)), src, func(token.Position, string) {}, scanner.ScanComments)
		for {
			_, tok, lit := sc.Scan()
			if tok == token.EOF {
				return nil
			}
			if tok == token.COMMENT && (strings.HasPrefix(lit, "//line ") || strings.HasPrefix(lit, "/*line ")) {
				return fmt.Errorf("line directive in %s prevents reliable coverage mapping", path)
			}
		}
	})
}
