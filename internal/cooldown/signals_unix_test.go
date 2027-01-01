//go:build !windows

package cooldown

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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

func TestSignalReachesChildExactlyOnce(t *testing.T) {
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
		{"SIGINT to coolinit alone in a terminal", true, alone(syscall.SIGINT), syscall.SIGINT},
		{"SIGINT to coolinit alone", false, alone(syscall.SIGINT), syscall.SIGINT},
		{"SIGINT to the group", false, group(syscall.SIGINT), syscall.SIGINT},
		{"SIGTERM to coolinit alone", false, alone(syscall.SIGTERM), syscall.SIGTERM},
		{"SIGTERM to the group", false, group(syscall.SIGTERM), syscall.SIGTERM},
		{"SIGHUP to coolinit alone", false, alone(syscall.SIGHUP), syscall.SIGHUP},
	} {
		t.Run(c.name, func(t *testing.T) {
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
			if got := strings.Split(strings.TrimSpace(string(must(os.ReadFile(log)))), "\n")[1:]; len(got) != 1 || got[0] != c.want.String() {
				t.Errorf("the child received %q, want exactly one %q", got, c.want)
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
