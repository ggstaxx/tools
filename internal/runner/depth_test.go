package runner

import "testing"

func TestDepthPriority(t *testing.T) {
	zero, one, two := 0, 1, 2
	for _, d := range []*int{nil, &zero, &one, &two} {
		parts := []part{{priority: 2}, {spot: true}, {}}
		prioritizeDirect(parts, d)
		want := 0
		if d == &zero || d == &one {
			want = 1
		}
		if parts[0].priority != 2 || parts[1].priority != 0 || parts[2].priority != want {
			t.Fatalf("priorities: %+v", parts)
		}
	}
}
