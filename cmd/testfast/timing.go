package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ggstaxx/tools/internal/planfmt"
)

// mergeTimingCache blends newly observed timings into the previous cache using
// an exponential moving average (0.7*old + 0.3*new) and prunes obsolete test
// keys when pruneKeep lists the full current inventory of the package.
func mergeTimingCache(prev, current map[string]time.Duration, pruneKeep []string) map[string]time.Duration {
	out := make(map[string]time.Duration, len(prev)+len(current))
	maps.Copy(out, prev)
	for name, d := range current {
		if old, ok := out[name]; ok && old > 0 {
			out[name] = (7*old + 3*d) / 10
		} else {
			out[name] = d
		}
	}
	if len(pruneKeep) > 0 {
		keepSet := make(map[string]struct{}, len(pruneKeep)+1)
		keepSet[planfmt.SetupTimingKey] = struct{}{}
		for _, name := range pruneKeep {
			keepSet[name] = struct{}{}
		}
		for k := range out {
			if _, ok := keepSet[k]; !ok {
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
			sum += d
		}
	}
	return sum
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

func readTimes(customPath, modPrefix string) map[string]map[string]time.Duration {
	times := map[string]map[string]time.Duration{}
	if path, err := resolveTimesPath(customPath, modPrefix); err == nil {
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &times) != nil {
			clear(times)
		}
	}
	return times
}

func writeTimes(customPath, modPrefix string, times map[string]map[string]time.Duration) error {
	path, err := resolveTimesPath(customPath, modPrefix)
	if err != nil {
		return err
	}
	data, err := json.Marshal(times)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + "." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
