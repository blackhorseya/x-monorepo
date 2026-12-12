//go:build unix

package config_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
)

// A file the loader checks is the file it loads: each file is read once, and the check and the load work on the same
// bytes. A named pipe serves its contents one open at a time, so a path that is opened twice reads two different files,
// the way a path replaced between two opens does, without leaning on timing. The first open gets the first content, every
// later open the next one. After each open the writer swaps a fresh pipe in at the path before it writes and closes the
// pipe it was opened on, so the next open of the path is made on the fresh pipe.
//
// Seen on macOS, rarely (once recorded in some hundreds of thousands of rounds of
// TestSnapshot_EveryOpenGetsItsOwnContents): the first read got the second content. Not seen in 150000 rounds on Linux.
// The cause is not known.

const sentinelKey = "snapshot-key-do-not-print"

// releaseTimeout is how long release waits for the writer to exit before it fails the test.
const releaseTimeout = 10 * time.Second

// serve makes a named pipe at path and answers its opens in order: contents[0] to the first, contents[1] to the next, and
// so on. After each open, and before it sends anything, the writer makes a new pipe and renames it over path; it then
// writes to and closes the pipe it was opened on, and then waits (awaitReaderGone) until the reader of that pipe has let
// go of it. The function it returns reports how many opens a reader made, and then stops the writer and waits for it to
// exit; call it after Load. Opens made by release itself are not counted. If the writer cannot link, make or swap in a
// pipe the function fails the test with the error.
func serve(t *testing.T, path string, contents ...string) func() int {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}
	// The next pipe is made beside path under a name no config search looks for (config.<ext>, config), and is renamed
	// over path, which is atomic: path always names a pipe. The pipe that is being replaced gets a second name, retired,
	// before the rename, so the writer can still reach it by name once path no longer leads to it.
	next := filepath.Join(filepath.Dir(path), ".next-"+filepath.Base(path))
	retired := filepath.Join(filepath.Dir(path), ".retired-"+filepath.Base(path))
	var opens atomic.Int32
	var stop atomic.Bool
	var failure error // set by the writer before it closes done, read by release after it has seen done closed
	done := make(chan struct{})
	go func() {
		defer close(done) // every way out (open failed, told to stop, contents all sent) closes done
		for _, c := range contents {
			if stop.Load() {
				return
			}
			f, err := os.OpenFile(path, os.O_WRONLY, 0) // blocks until a reader opens the pipe
			if err != nil {
				failure = fmt.Errorf("open the pipe for writing: %w", err)

				return
			}
			if stop.Load() { // the reader is release's: it is only there to let the writer go
				_ = f.Close()

				return
			}
			opens.Add(1) // counted as soon as the reader is there, before it has read anything
			if err := os.Link(path, retired); err != nil {
				failure = fmt.Errorf("give the pipe a second name: %w", err)
				_ = f.Close()

				return
			}
			if err := syscall.Mkfifo(next, 0o600); err != nil {
				failure = fmt.Errorf("make the next pipe: %w", err)
				_ = os.Remove(retired)
				_ = f.Close()

				return
			}
			if err := os.Rename(next, path); err != nil {
				failure = fmt.Errorf("swap the next pipe in: %w", err)
				_ = os.Remove(next)
				_ = os.Remove(retired)
				_ = f.Close()

				return
			}
			_, _ = f.WriteString(c)
			_ = f.Close()
			awaitReaderGone(retired, &stop)
			_ = os.Remove(retired)
		}
	}()
	var once sync.Once
	release := func() {
		once.Do(func() {
			// Stop is set before the reader opens, so a writer that gets past its open because of this reader sees it. The
			// reader reads nothing and stays open until the writer has exited. The writer only changes what path names
			// after an open has succeeded and it has seen that stop is not set, and it looks at stop again before its
			// next open: so this reader either opens the pipe the writer is about to open or finds the writer already
			// told to stop.
			stop.Store(true)
			r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err == nil {
				defer func() { _ = r.Close() }()
			}
			select {
			case <-done:
				if failure != nil {
					t.Errorf("the pipe writer failed: %v", failure)
				}
			case <-time.After(releaseTimeout):
				if err != nil {
					t.Errorf("the pipe writer did not exit within %s: release could not open a reader to let it go: %v", releaseTimeout, err)
				} else {
					t.Errorf("the pipe writer did not exit within %s of release", releaseTimeout)
				}
			}
		})
	}
	t.Cleanup(release)

	return func() int {
		n := int(opens.Load())
		release()

		return n
	}
}

// awaitReaderGone returns once nobody has the pipe named by retired open for reading, or stop is set, or a while has
// passed. It is given the name of the pipe that has just been replaced at the path, never the path itself: a pipe with no
// reader refuses a non-blocking open for writing (ENXIO), which is how it is told, but an open like that on the path can
// pair with the next reader of the path and hand it an empty file. A reader that opens the path after the rename does not
// reach the retired pipe. The repeated opens matter on macOS for another reason: without them a reader was seen to stay
// in read after the writer had written and closed, and with them that was not seen again. Stop ends the wait; release
// may be holding this very pipe open.
func awaitReaderGone(retired string, stop *atomic.Bool) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !stop.Load() {
		f, err := os.OpenFile(retired, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return // ENXIO: no reader (or the pipe is gone)
		}
		_ = f.Close()
		runtime.Gosched()
	}
}

// loadBounded runs Load and gives up after a while: a loader that opens the pipe again waits for a writer.
func loadBounded(t *testing.T) (*config.AppConfig, error) {
	t.Helper()
	type result struct {
		cfg *config.AppConfig
		err error
	}
	ch := make(chan result, 1)
	go func() {
		cfg, err := config.Load()
		ch <- result{cfg, err}
	}()
	select {
	case r := <-ch:
		return r.cfg, r.err
	case <-time.After(20 * time.Second):
		t.Fatal("Load did not return: it is waiting for a second writer on a file it already read")

		return nil, nil
	}
}

func TestSnapshot_BaseIsReadOnce(t *testing.T) {
	secretBase := "auth:\n  mode: required\n  api_keys: " + sentinelKey + "\n"
	for _, c := range []struct {
		name     string
		contents []string
		setup    func(t *testing.T, dir string) string // returns the path the pipe is made at
	}{
		{"APP_CONFIG, the first read has a secret and the second does not", []string{secretBase, "{}\n"},
			func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "base.yaml")
				t.Setenv("APP_CONFIG", p)

				return p
			}},
		{"the file found in ./configs, the first read has a secret and the second does not", []string{secretBase, "{}\n"},
			func(t *testing.T, dir string) string {
				if err := os.Mkdir(filepath.Join(dir, "configs"), 0o700); err != nil {
					t.Fatal(err)
				}

				return filepath.Join(dir, "configs", "config.yaml")
			}},
		{"the file found in ., the first read has a secret and the second does not", []string{secretBase, "{}\n"},
			func(t *testing.T, dir string) string { return filepath.Join(dir, "config.yaml") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := chdirTemp(t)
			opened := serve(t, c.setup(t, dir), c.contents...)
			cfg, err := loadBounded(t)
			if err == nil {
				t.Fatalf("a base file that held a secret key was accepted (auth.api_keys loaded as %q)", cfg.Auth.APIKeys)
			}
			if !strings.Contains(err.Error(), "auth.api_keys") || !strings.Contains(err.Error(), "does not belong in the base config file") {
				t.Errorf("error %q is not the base-secret refusal", err)
			}
			if strings.Contains(err.Error(), sentinelKey) {
				t.Errorf("the error carries the value from the file: %q", err)
			}
			if n := opened(); n != 1 {
				t.Errorf("the base file was opened %d times, want 1", n)
			}
		})
	}
	// Both ways round: what is read is what is used, whichever read came first.
	t.Run("the first read has no secret and the second has one: the first is what loads", func(t *testing.T) {
		dir := chdirTemp(t)
		p := filepath.Join(dir, "base.yaml")
		t.Setenv("APP_CONFIG", p)
		opened := serve(t, p, "log:\n  level: debug\n", secretBase)
		cfg, err := loadBounded(t)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.Log.Level != "debug" || cfg.Auth.APIKeys != "" {
			t.Errorf("loaded log.level=%q auth.api_keys=%q, want debug and none", cfg.Log.Level, cfg.Auth.APIKeys)
		}
		if n := opened(); n != 1 {
			t.Errorf("the base file was opened %d times, want 1", n)
		}
	})
}

func TestSnapshot_OverlayIsReadOnce(t *testing.T) {
	t.Run("the first read is not an overlay, the second is: the first is what is judged", func(t *testing.T) {
		dir := chdirTemp(t)
		p := filepath.Join(dir, "secrets.yaml")
		t.Setenv("APP_CONFIG_OVERLAY", p)
		opened := serve(t, p, "http:\n  addr: \":1\"\n", "redis:\n  url: redis://"+sentinelKey+"\n")
		if _, err := loadBounded(t); err == nil {
			t.Fatal("an overlay that held a key that is not a secret key was accepted")
		}
		if n := opened(); n != 1 {
			t.Errorf("the overlay was opened %d times, want 1", n)
		}
	})
	t.Run("the first read is an overlay, the second is not: the first is what loads", func(t *testing.T) {
		dir := chdirTemp(t)
		p := filepath.Join(dir, "secrets.yaml")
		t.Setenv("APP_CONFIG_OVERLAY", p)
		opened := serve(t, p, "redis:\n  url: redis://one\n", "http:\n  addr: \":1\"\n")
		cfg, err := loadBounded(t)
		if err != nil || cfg.Redis.URL != "redis://one" {
			t.Fatalf("Load = %v, redis.url=%q", err, cfg.Redis.URL)
		}
		if n := opened(); n != 1 {
			t.Errorf("the overlay was opened %d times, want 1", n)
		}
	})
}

// A pipe nobody ever opens for reading must not hold the test up: serve's release lets the writer go and returns, with
// no open counted.
func TestSnapshot_ReleaseWithoutReader(t *testing.T) {
	opened := serve(t, filepath.Join(t.TempDir(), "p"), "one\n", "two\n")
	got := make(chan int, 1)
	go func() { got <- opened() }()
	select {
	case n := <-got:
		if n != 0 {
			t.Errorf("the pipe was opened %d times with no reader, want 0", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release did not return within 5s with no reader: the writer is still waiting to open the pipe")
	}
}

// readBounded reads path the way a loader that opens it again would, and gives up after readTimeout so that a reader
// stuck on a pipe fails in the assertion that asked for it, not at the package timeout.
func readBounded(t *testing.T, path, what string) string {
	t.Helper()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := os.ReadFile(path)
		ch <- result{data, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("%s: read %s: %v", what, filepath.Base(path), r.err)
		}

		return string(r.data)
	case <-time.After(readTimeout):
		t.Fatalf("%s: read %s did not return within %s", what, filepath.Base(path), readTimeout)

		return ""
	}
}

// readTimeout is how long readBounded waits for one read.
const readTimeout = 5 * time.Second

// repeatReads is how many times TestSnapshot_EveryOpenGetsItsOwnContents runs its two reads. The helper does not depend on
// chance to keep two reads apart; the number only decides how often a helper that does shows it.
const repeatReads = 50

// Two opens of one path are two reads: the first gets the first content, the second gets the second, and both are
// counted. Every round has a path of its own.
func TestSnapshot_EveryOpenGetsItsOwnContents(t *testing.T) {
	dir := t.TempDir()
	for round := range repeatReads {
		p := filepath.Join(dir, "p"+strconv.Itoa(round))
		opened := serve(t, p, "first\n", "second\n")
		if got := readBounded(t, p, "round "+strconv.Itoa(round)+", first read"); got != "first\n" {
			t.Fatalf("round %d: first read = %q, want %q", round, got, "first\n")
		}
		if got := readBounded(t, p, "round "+strconv.Itoa(round)+", second read"); got != "second\n" {
			t.Fatalf("round %d: second read = %q, want %q", round, got, "second\n")
		}
		if n := opened(); n != 2 {
			t.Fatalf("round %d: the pipe was opened %d times, want 2", round, n)
		}
	}
}
