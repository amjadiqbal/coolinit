package cooldown

import (
	"io"
	"os"
)

// Windows has no signals between processes. Ctrl-C and Ctrl-Break are console
// events that Windows delivers to every process on the console, so the child
// gets them without help. coolinit catches the event only to outlive the child
// and delete the temporary config. Ending coolinit alone, with Task Manager or
// taskkill /F, cannot be caught: the child keeps running and the config stays.

var forwarded = []os.Signal{os.Interrupt}

type relay struct{}

func startRelay() (*relay, error)             { return &relay{}, nil }
func (*relay) pass(os.Signal, *os.Process)    {}
func (*relay) close()                         {}
func witness(in io.Reader, out io.Writer) int { return 2 }
