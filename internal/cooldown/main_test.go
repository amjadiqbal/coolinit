package cooldown

import (
	"os"
	"testing"
)

// TestMain lets the test binary stand in for coolinit, which starts a copy of
// itself, and for the command that coolinit runs in the signal tests.
func TestMain(m *testing.M) {
	app := App{Version: "test", Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
	if len(os.Args) > 1 && (os.Args[1] == witnessCommand || os.Args[1] == "run") {
		os.Exit(app.Main(os.Args[1:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "signal-child" {
		os.Exit(signalChild(os.Args[2]))
	}
	os.Exit(m.Run())
}
