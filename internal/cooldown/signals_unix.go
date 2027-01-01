//go:build !windows

package cooldown

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// A signal can reach coolinit in two ways. Ctrl-C in a terminal, and many
// supervisors, signal every process in the group, so the child has it already.
// "kill <pid>" signals coolinit alone, so the child needs it passed on.
// Forwarding blindly would deliver the first kind twice, and Terraform takes a
// second interrupt as an order to stop at once, without saving its work.
//
// Neither Go nor the operating system says which kind arrived. So coolinit
// keeps a tiny copy of itself, the witness, in the same process group. If the
// witness received the signal too, it went to the group and is not forwarded.

var forwarded = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// settle gives a signal sent to the whole group time to reach the witness.
const settle = 100 * time.Millisecond

type relay struct {
	cmd     *exec.Cmd
	ask     io.WriteCloser
	answers *bufio.Reader
}

// startRelay starts the witness and returns once it is listening for signals.
func startRelay() (*relay, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r := &relay{cmd: exec.Command(self, witnessCommand)}
	if r.ask, err = r.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := r.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	r.answers = bufio.NewReader(out)
	if err := r.cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start the signal helper: %w", err)
	}
	if _, err := r.answers.ReadString('\n'); err != nil {
		r.close()
		return nil, fmt.Errorf("the signal helper did not start: %w", err)
	}
	return r, nil
}

// pass forwards a signal to the child unless the whole group received it.
func (r *relay) pass(s os.Signal, child *os.Process) {
	answer := ""
	if _, err := fmt.Fprintf(r.ask, "%d\n", s); err == nil {
		answer, _ = r.answers.ReadString('\n')
	}
	// Without a witness, assume an interrupt is Ctrl-C: missing one is safer
	// than sending a second one.
	if answer == "group\n" || (answer == "" && s == os.Interrupt) {
		return
	}
	_ = child.Signal(s)
}

func (r *relay) close() {
	r.ask.Close() // the witness exits when its input ends
	_ = r.cmd.Wait()
}

// witness is the helper process. For each signal number it reads, it answers
// whether it received that signal as well.
func witness(in io.Reader, out io.Writer) int {
	received := make(chan os.Signal, 16)
	signal.Notify(received, forwarded...)
	fmt.Fprintln(out, "ready")
	count := map[os.Signal]int{}
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		n, err := strconv.Atoi(lines.Text())
		if err != nil {
			return 2
		}
		time.Sleep(settle)
		for len(received) > 0 {
			count[<-received]++
		}
		answer := "alone"
		if s := syscall.Signal(n); count[s] > 0 {
			count[s]--
			answer = "group"
		}
		fmt.Fprintln(out, answer)
	}
	return 0
}
