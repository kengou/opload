package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestFileLock_SerialisesReadModifyWrite(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "counter")
	if err := os.WriteFile(counter, []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	addOne := func() error {
		data, err := os.ReadFile(counter)
		if err != nil {
			return err
		}
		n, err := strconv.Atoi(string(data))
		if err != nil {
			return err
		}
		return os.WriteFile(counter, []byte(strconv.Itoa(n+1)), 0600)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range 50 {
				if err := withFileLock(counter, addOne); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if data, err := os.ReadFile(counter); err != nil || string(data) != "100" {
		t.Errorf("counter = %q, %v; want 100", data, err)
	}
	fi, err := os.Stat(filepath.Join(filepath.Dir(counter), ".counter.lock"))
	if err != nil {
		t.Fatalf("lock file was removed: %v", err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("lock file mode = %o, want 600", fi.Mode().Perm())
	}
}

func TestFileLock_ReturnsFnErrorAndReleases(t *testing.T) {
	target := filepath.Join(t.TempDir(), "f")
	want := errors.New("from fn")
	if err := withFileLock(target, func() error { return want }); !errors.Is(err, want) {
		t.Errorf("err = %v, want the error of fn", err)
	}
	if err := withFileLock(target, func() error { return nil }); err != nil {
		t.Errorf("lock not released after an error: %v", err)
	}
}

func TestFileLock_TimeoutNamesLockFile(t *testing.T) {
	old := fileLockWait
	fileLockWait = 60 * time.Millisecond
	t.Cleanup(func() { fileLockWait = old })
	target := filepath.Join(t.TempDir(), "f")

	err := withFileLock(target, func() error {
		return withFileLock(target, func() error {
			t.Error("fn ran while the lock was held")
			return nil
		})
	})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(filepath.Dir(target), ".f.lock")) {
		t.Errorf("err = %v, want one naming the lock file", err)
	}
}

// fileLockWithin1s returns the error of take, which must not block.
func fileLockWithin1s(t *testing.T, take func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- take() }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Second):
		t.Fatal("no answer within 1s")
		return nil
	}
}

// fileLockTakers are the two ways to the lock file ".f.lock" in dir; each calls
// ran once it holds the lock.
var fileLockTakers = map[string]func(dir string, ran func()) error{
	"withFileLock": func(dir string, ran func()) error {
		return withFileLock(filepath.Join(dir, "f"), func() error { ran(); return nil })
	},
	"lockWithin": func(dir string, ran func()) error {
		f, err := lockWithin(filepath.Join(dir, ".f.lock"), time.Second)
		if err != nil {
			return err
		}
		ran()
		return f.Close()
	},
}

// Whatever else is at the path of a lock file, it is an error and never a wait.
func TestFileLock_RefusesWhatIsNoRegularFile(t *testing.T) {
	for taker, take := range fileLockTakers {
		for kind, create := range map[string]func(t *testing.T, path string) error{
			"FIFO":      func(_ *testing.T, path string) error { return syscall.Mkfifo(path, 0600) },
			"directory": func(_ *testing.T, path string) error { return os.Mkdir(path, 0700) },
			"socket": func(t *testing.T, path string) error {
				t.Chdir(filepath.Dir(path)) // a socket path must be short
				l, err := net.Listen("unix", filepath.Base(path))
				if err == nil {
					t.Cleanup(func() { l.Close() })
				}
				return err
			},
			"symlink to a FIFO": func(_ *testing.T, path string) error {
				if err := syscall.Mkfifo(path+".fifo", 0600); err != nil {
					return err
				}
				return os.Symlink(path+".fifo", path)
			},
		} {
			t.Run(taker+", "+kind, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, ".f.lock")
				if err := create(t, path); err != nil {
					t.Fatal(err)
				}
				var ran atomic.Bool
				err := fileLockWithin1s(t, func() error { return take(dir, func() { ran.Store(true) }) })
				if want := "open lock file: " + path + " is not a regular file"; err == nil || err.Error() != want {
					t.Errorf("err = %v, want %q", err, want)
				}
				if ran.Load() {
					t.Error("the lock was taken")
				}
			})
		}
	}
}

func TestFileLock_AcceptsRegularFile(t *testing.T) {
	for taker, take := range fileLockTakers {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, symlink %v", taker, linked), func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, ".f.lock")
				file := path
				if linked {
					file = filepath.Join(dir, "real.lock")
					if err := os.Symlink(file, path); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(file, []byte("kept"), 0600); err != nil {
					t.Fatal(err)
				}
				var ran atomic.Bool
				if err := fileLockWithin1s(t, func() error { return take(dir, func() { ran.Store(true) }) }); err != nil || !ran.Load() {
					t.Errorf("err = %v, lock taken = %v", err, ran.Load())
				}
				if linked {
					requireSymlink(t, path)
				}
				if data, err := os.ReadFile(file); err != nil || string(data) != "kept" {
					t.Errorf("lock file holds %q, %v", data, err)
				}
			})
		}
	}
}
