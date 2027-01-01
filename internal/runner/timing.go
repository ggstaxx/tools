package runner

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/cachelock"
	"github.com/ggstaxx/tools/internal/planfmt"
)

const maxTimingDuration = 24 * time.Hour

type timingSample struct {
	Duration     time.Duration
	OnlyIfSlower bool
}
type timingCache map[string]map[string]time.Duration

func clamp(d time.Duration) time.Duration          { return min(max(d, 0), maxTimingDuration) }
func addCost(total, d time.Duration) time.Duration { return total + min(clamp(d), math.MaxInt64-total) }

// Replay against the latest values. Only the original reader's keys are
// eligible for pruning, even when a sibling checkout added more meanwhile.
func mergeTimingCache(latest, snapshot map[string]time.Duration, current map[string]timingSample, pruneKeep []string) map[string]time.Duration {
	out := make(map[string]time.Duration, len(latest))
	for k, v := range latest {
		out[k] = clamp(v)
	}
	for k, s := range current {
		old, d := out[k], clamp(s.Duration)
		switch {
		case s.OnlyIfSlower && d <= old:
			continue
		case old == 0:
			out[k] = d
		case k == planfmt.SetupTimingKey:
			out[k] = (7*old + 3*d) / 10
		default:
			out[k] = max(d, (3*old+d)/4)
		}
	}
	if len(pruneKeep) > 0 {
		keep := map[string]bool{planfmt.SetupTimingKey: true}
		for _, k := range pruneKeep {
			keep[k] = true
		}
		for k := range snapshot {
			if !keep[k] {
				delete(out, k)
			}
		}
	}
	return out
}

func pkgEstimatedCost(took map[string]time.Duration) time.Duration {
	var sum time.Duration
	for k, d := range took {
		if k != planfmt.SetupTimingKey {
			sum = addCost(sum, d)
		}
	}
	return sum
}

func medianSetup(ds []time.Duration) time.Duration {
	slices.Sort(ds)
	return (clamp(ds[(len(ds)-1)/2]) + clamp(ds[len(ds)/2])) / 2
}

func resolveTimesPath(customPath, modPrefix string) (string, error) {
	if customPath != "" {
		return customPath, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	slug := "default"
	if modPrefix != "" {
		slug = strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(modPrefix)
	}
	return filepath.Join(dir, "ggstaxx-testfast", slug+"-times.json"), nil
}

func loadTimes(path string) (timingCache, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return timingCache{}, nil
	}
	if err != nil {
		return nil, err
	}
	var raw map[string]map[string]*time.Duration
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	invalid := errors.New("invalid null timing cache value")
	if raw == nil {
		return nil, invalid
	}
	times := timingCache{}
	for k, m := range raw {
		if m == nil {
			return nil, invalid
		}
		times[k] = map[string]time.Duration{}
		for name, d := range m {
			if d == nil {
				return nil, invalid
			}
			times[k][name] = clamp(*d)
		}
	}
	return times, nil
}

func readTimes(ctx context.Context, path string) (timingCache, error) {
	var times timingCache
	err := cachelock.WithLock(ctx, path, func() error {
		var err error
		times, err = loadTimes(path)
		return err
	})
	return times, err
}

func writeTimes(ctx context.Context, path string, snapshot timingCache, pkgs []*pkg, o Options) error {
	return cachelock.WithLock(ctx, path, func() error {
		latest, err := loadTimes(path)
		if err != nil {
			return err
		}
		for _, p := range pkgs {
			if len(p.samples) == 0 {
				continue
			}
			var keep []string
			if o.Run == "" && !p.filtered && p.planMode == "all" {
				keep = p.discovered
			}
			k := p.key(o)
			latest[k] = mergeTimingCache(latest[k], snapshot[k], p.samples, keep)
		}
		data, err := json.Marshal(latest)
		if err != nil {
			return err
		}
		return cachelock.AtomicReplace(path, data)
	})
}
