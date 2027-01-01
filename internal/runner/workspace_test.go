package runner

import (
	"testing"

	"github.com/ggstaxx/tools/internal/workspace"
)

func TestWorkspaceVariantKeys(t *testing.T) {
	p := pkg{ImportPath: "example.org/p"}
	o := Options{Tags: "example"}
	o.identity.GOOS, o.identity.GOARCH = "linux", "amd64"
	if p.key(o) != "example.org/p tags=example" || p.variantKey(o) != "example.org/p linux/amd64 goflags= race=false short=false tags=example" {
		t.Fatal("v1 key changed")
	}
	times, fail := map[string]bool{p.key(o): true}, map[string]bool{p.variantKey(o): true}
	for _, dir := range []string{".", "other"} {
		o.work = &workspace.Workspace{WorkFileRel: "go.work", Modules: []workspace.Module{{ModulePath: "example.org/p", ModuleRel: dir}}}
		if times[p.key(o)] || fail[p.variantKey(o)] {
			t.Fatal("workspace cache collision")
		}
		times[p.key(o)], fail[p.variantKey(o)] = true, true
	}
}
