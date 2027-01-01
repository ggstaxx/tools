// Package cachelock serializes cache transactions across processes.
package cachelock

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

// WithLock runs fn under an exclusive OS lock. The sibling lock file must
// remain in place forever so all contenders lock the same file across renames.
func WithLock(ctx context.Context, target string, fn func() error) error {
	return WithLockTimeout(ctx, target, 2*time.Second, fn)
}

// WithLockTimeout bounds lock acquisition only. The caller controls fn's lifetime.
func WithLockTimeout(ctx context.Context, target string, timeout time.Duration, fn func() error) error {
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := wait.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(target+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	for delay := time.Millisecond; ; delay = min(delay*2, 40*time.Millisecond) {
		if err := wait.Err(); err != nil {
			return err
		}
		ok, err := tryLock(f)
		if err != nil {
			return err
		}
		if ok {
			defer unlock(f)
			return fn()
		}
		select {
		case <-wait.Done():
			return wait.Err()
		case <-time.After(delay + rand.N(delay)):
		}
	}
}

// AtomicReplace publishes data from a private temp file on the same volume.
func AtomicReplace(target string, data []byte) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".cache-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return rename(f.Name(), target)
}
