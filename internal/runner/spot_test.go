package runner

import (
	"testing"
	"time"

	"github.com/ggstaxx/tools/internal/planfmt"
)

func TestSpotPriority(t *testing.T) {
	p := &pkg{tests: []string{"TestFailed", "TestSpot"}, previous: map[string]FailureEntry{"TestFailed": {}}, spotSet: map[string]bool{"TestSpot": true}, filtered: true}
	parts := p.schedule(nil, time.Hour, false)
	if len(parts) != 2 || parts[0].priority != 2 || parts[0].spot || parts[1].priority != 0 || !parts[1].spot || parts[0].allTests || parts[1].allTests {
		t.Fatal(parts)
	}
}

func TestExpectedResultsForExamples(t *testing.T) {
	p := part{pkg: &pkg{ImportPath: "p"}, tests: []string{"Example"}}
	events, err := p.checkAttempt([]planfmt.TestEvent{{Package: "p", Test: "Example", Parent: "Example", Status: "pass"}}, 2, nil)
	if err != nil || len(unsettledTests(p.tests, events, 2)) != 0 {
		t.Fatalf("expected one example result: %v %v", events, err)
	}
}
