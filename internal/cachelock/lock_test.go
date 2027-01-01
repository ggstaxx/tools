package cachelock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestWorker(t *testing.T) {
	args := os.Args
	if len(args) < 4 || args[len(args)-3] != "--cachelock-worker" {
		return
	}
	path := args[len(args)-2]
	for range 10 {
		err := WithLock(t.Context(), path, func() error {
			if args[len(args)-1] == "hold" {
				fmt.Print("!")
				time.Sleep(time.Minute)
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			n, err := strconv.Atoi(string(data))
			if err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			return AtomicReplace(path, []byte(strconv.Itoa(n+1)))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func worker(t *testing.T, path string) *exec.Cmd {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorker$", "--", "--cachelock-worker", path, "increment")
	cmd.Stderr = os.Stderr
	return cmd
}

func TestContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "count")
	if err := AtomicReplace(path, []byte("0")); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		t.Run("worker", func(t *testing.T) {
			t.Parallel()
			if out, err := worker(t, path).Output(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
	t.Cleanup(func() {
		if data, err := os.ReadFile(path); err != nil || string(data) != "40" {
			t.Fatalf("%q %v", data, err)
		}
		if _, err := os.Stat(path + ".lock"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestKilledHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	cmd := worker(t, path)
	cmd.Args[len(cmd.Args)-1] = "hold"
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	if _, err = io.ReadFull(pipe, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	fn := func() error { return nil }
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := WithLock(ctx, path, fn); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, stop)
	if err := WithLock(ctx, path, fn); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := WithLock(t.Context(), path, fn); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "count")
	for _, data := range []string{"", "invalid"} {
		if err := AtomicReplace(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		if err := WithLock(t.Context(), path, func() error {
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			_, err = strconv.Atoi(string(b))
			return err
		}); !errors.Is(err, strconv.ErrSyntax) {
			t.Fatal(err)
		}
		if err := WithLock(t.Context(), path, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWithLockTimeout(t *testing.T) {
	target := filepath.Join(t.TempDir(), "index")
	err := WithLockTimeout(t.Context(), target, 10*time.Minute, func() error {
		return WithLockTimeout(t.Context(), target, 20*time.Millisecond, func() error {
			t.Fatal("acquired a held lock")
			return nil
		})
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := WithLock(t.Context(), target, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
