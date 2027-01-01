package worktree

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// InputFields includes both test packages and the patterns needed to check
// an output that will only be created after go list returns.
const InputFields = "EmbedFiles,TestEmbedFiles,XTestEmbedFiles,EmbedPatterns,TestEmbedPatterns,XTestEmbedPatterns,GoFiles,CgoFiles,TestGoFiles,XTestGoFiles"

type Inputs struct {
	EmbedFiles, TestEmbedFiles, XTestEmbedFiles          []string
	EmbedPatterns, TestEmbedPatterns, XTestEmbedPatterns []string
	GoFiles, CgoFiles, TestGoFiles, XTestGoFiles         []string
}

func (in Inputs) Embeds() []string {
	return slices.Concat(in.EmbedFiles, in.TestEmbedFiles, in.XTestEmbedFiles)
}

func (in Inputs) Check(dir string, outputs []string) ([]string, error) {
	var names []string
	for _, file := range slices.Concat(in.Embeds(), in.GoFiles, in.CgoFiles, in.TestGoFiles, in.XTestGoFiles) {
		name := path.Join(dir, file)
		if slices.Contains(outputs, name) {
			return nil, fmt.Errorf("tool output %q conflicts with a build input", name)
		}
		names = append(names, name)
	}
	for _, output := range outputs {
		rel := output
		if dir != "." {
			var ok bool
			rel, ok = strings.CutPrefix(output, dir+"/")
			if !ok {
				continue
			}
		}
		// A matching directory recursively includes the output as well.
		for _, pattern := range slices.Concat(in.EmbedPatterns, in.TestEmbedPatterns, in.XTestEmbedPatterns) {
			for name := rel; name != "." && name != "/"; name = path.Dir(name) {
				match, err := path.Match(strings.TrimPrefix(pattern, "all:"), name)
				if err != nil || match {
					return nil, fmt.Errorf("tool output %q conflicts with a build input", output)
				}
			}
		}
	}
	return names, nil
}

// CheckoutRoot canonicalizes aliases before resolving go list paths.
func CheckoutRoot(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// root has already been resolved. Versioned vendor packages keep their
// checkout location just like packages supplied by a local replacement.
func ResolvedRel(root, dir string) string {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
}
