//go:build !windows

package cooldown

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// On Windows there is nothing to forward; signals_windows.go says why.

// signalChild logs its PID and then every signal it gets. It exits with 7 a
// while after the first one, so that a duplicate would be logged too.
func signalChild(log string) int {
	received := make(chan os.Signal, 16)
	signal.Notify(received, forwarded...)
	f, err := os.OpenFile(log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return 2
	}
	fmt.Fprintln(f, os.Getpid())
	end := time.After(20 * time.Second)
	for {
		select {
		case s := <-received:
			fmt.Fprintln(f, s)
			end = time.After(5 * settle)
		case <-end:
			return 7
		}
	}
}

func TestEachSignalReachesChildOnce(t *testing.T) {
	alone := func(s syscall.Signal) func(int, *os.File) error {
		return func(pid int, _ *os.File) error { return syscall.Kill(pid, s) }
	}
	group := func(s syscall.Signal) func(int, *os.File) error {
		return func(pid int, _ *os.File) error { return syscall.Kill(-pid, s) }
	}
	ctrlC := func(_ int, tty *os.File) error { _, err := tty.Write([]byte{3}); return err }

	for _, c := range []struct {
		name     string
		terminal bool
		send     func(pid int, tty *os.File) error
		want     syscall.Signal
	}{
		{"Ctrl-C in a terminal", true, ctrlC, syscall.SIGINT},
		{"Ctrl-C twice in a terminal", true, func(pid int, tty *os.File) error {
			if err := ctrlC(pid, tty); err != nil {
				return err
			}
			time.Sleep(3 * settle)
			return ctrlC(pid, tty)
		}, syscall.SIGINT},
		{"SIGINT to coolinit alone in a terminal", true, alone(syscall.SIGINT), syscall.SIGINT},
		{"SIGINT to coolinit alone", false, alone(syscall.SIGINT), syscall.SIGINT},
		{"SIGINT to the group", false, group(syscall.SIGINT), syscall.SIGINT},
		{"SIGTERM to coolinit alone", false, alone(syscall.SIGTERM), syscall.SIGTERM},
		{"SIGTERM to the group", false, group(syscall.SIGTERM), syscall.SIGTERM},
		{"SIGHUP to coolinit alone", false, alone(syscall.SIGHUP), syscall.SIGHUP},
	} {
		t.Run(c.name, func(t *testing.T) {
			sent := 1
			if strings.Contains(c.name, "twice") {
				sent = 2
			}
			home := isolate(t)
			tmp := filepath.Join(home, "tmp")
			if err := os.Mkdir(tmp, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMPDIR", tmp)
			log := filepath.Join(home, "log")
			self := must(os.Executable())
			cmd := exec.Command(self, "run", "--", self, "signal-child", log)

			var tty *os.File
			if c.terminal {
				var err error
				if tty, err = pty.Start(cmd); err != nil {
					t.Fatal(err)
				}
				defer tty.Close()
				go func() { _, _ = io.Copy(io.Discard, tty) }()
			} else {
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()

			var child int
			for deadline := time.Now().Add(10 * time.Second); child == 0; time.Sleep(10 * time.Millisecond) {
				text, _ := os.ReadFile(log)
				if line, _, ok := strings.Cut(string(text), "\n"); ok {
					child = must(strconv.Atoi(line))
				} else if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("the child did not start")
				}
			}
			if m, _ := filepath.Glob(filepath.Join(tmp, "coolinit-*", "cli.tfrc")); len(m) != 1 {
				t.Errorf("expected one temporary config, found %v", m)
			}
			if err := c.send(cmd.Process.Pid, tty); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-exited:
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 7 {
					t.Errorf("coolinit ended with %v, want the child's exit code 7", err)
				}
			case <-time.After(10 * time.Second):
				_ = syscall.Kill(child, syscall.SIGKILL)
				_ = cmd.Process.Kill()
				t.Fatal("the signal did not stop coolinit")
			}
			if got := strings.Split(strings.TrimSpace(string(must(os.ReadFile(log)))), "\n")[1:]; strings.Join(got, ",") != strings.Repeat(","+c.want.String(), sent)[1:] {
				t.Errorf("the child received %q, want %q %d time(s)", got, c.want, sent)
			}
			if err := syscall.Kill(child, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("the child is still there: %v", err)
			}
			if left := must(os.ReadDir(tmp)); len(left) != 0 {
				t.Errorf("left behind in the temporary directory: %v", left)
			}
		})
	}
}

// buffer collects terminal output while the test reads it.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// TestInterruptedApply stops a real apply. Its state goes to a fake backend
// that can hold the save open, which is when a forced stop loses state.
func TestInterruptedApply(t *testing.T) {
	const forced = "Two interrupts received"
	ctrlC := func(_ int, tty *os.File) error { _, err := tty.Write([]byte{3}); return err }
	alone := func(s syscall.Signal) func(int, *os.File) error {
		return func(pid int, _ *os.File) error { return syscall.Kill(pid, s) }
	}
	for _, c := range []struct {
		name   string
		send   func(int, *os.File) error
		repeat bool
	}{
		{"one Ctrl-C", ctrlC, false},
		{"repeated Ctrl-C", ctrlC, true},
		{"SIGINT to coolinit alone", alone(syscall.SIGINT), false},
		{"SIGTERM to coolinit alone", alone(syscall.SIGTERM), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			forEachTool(t, func(t *testing.T, tool string) {
				saving := make(chan struct{}, 100)
				release := make(chan struct{})
				var saved sync.Once
				done := make(chan struct{})
				backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost {
						http.NotFound(w, r)
						return
					}
					_, _ = io.Copy(io.Discard, r.Body)
					saving <- struct{}{}
					<-release
					saved.Do(func() { close(done) })
				}))
				defer backend.Close()
				releaseOnce := sync.OnceFunc(func() { close(release) })
				defer releaseOnce()

				write(t, "main.tf", fmt.Sprintf("terraform {\n  backend \"http\" {\n    address = %q\n  }\n}\n"+
					"resource \"terraform_data\" \"slow\" {\n  provisioner \"local-exec\" {\n"+
					"    command = \"touch started && exec sleep 20\"\n  }\n}\n", backend.URL))
				self := must(os.Executable())
				if out, err := exec.Command(self, "run", "--", tool, "init", "-no-color").CombinedOutput(); err != nil {
					t.Fatalf("init: %v\n%s", err, out)
				}
				cmd := exec.Command(self, "run", "--", tool, "apply", "-auto-approve", "-no-color")
				tty, err := pty.Start(cmd)
				if err != nil {
					t.Fatal(err)
				}
				defer tty.Close()
				var out buffer
				go func() { _, _ = io.Copy(&out, tty) }()
				exited := make(chan error, 1)
				go func() { exited <- cmd.Wait() }()
				wait := func(what string, ch <-chan struct{}) {
					t.Helper()
					select {
					case <-ch:
					case <-time.After(30 * time.Second):
						_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
						t.Fatalf("timed out waiting for %s\n%s", what, out.String())
					}
				}

				started := make(chan struct{})
				go func() {
					for range 1000 {
						if _, err := os.Stat("started"); err == nil {
							close(started)
							return
						}
						time.Sleep(20 * time.Millisecond)
					}
				}()
				wait("the apply", started)
				if err := c.send(cmd.Process.Pid, tty); err != nil {
					t.Fatal(err)
				}
				wait("the state save", saving)
				time.Sleep(3 * settle) // a duplicate signal would have arrived by now
				if strings.Contains(out.String(), forced) {
					t.Fatalf("one signal forced a stop\n%s", out.String())
				}
				if c.repeat {
					// Terraform gives up on the second press. OpenTofu needs a third
					// while a provisioner runs, with or without coolinit.
					for range 3 {
						if strings.Contains(out.String(), forced) {
							break
						}
						if err := c.send(cmd.Process.Pid, tty); err != nil {
							break // it has already exited
						}
						time.Sleep(10 * settle)
					}
				} else {
					releaseOnce()
					wait("the saved state", done)
				}
				select {
				case err := <-exited:
					if err == nil {
						t.Error("an interrupted apply reported success")
					}
				case <-time.After(15 * time.Second):
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					t.Fatalf("still running\n%s", out.String())
				}
				time.Sleep(settle) // let the last output arrive
				if got := strings.Contains(out.String(), forced); got != c.repeat {
					t.Errorf("forced stop: %v, want %v\n%s", got, c.repeat, out.String())
				}
				if err := syscall.Kill(-cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Errorf("a process is still running: %v", err)
				}
			})
		})
	}
}
