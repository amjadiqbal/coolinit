// Command coolinit keeps Terraform and OpenTofu from installing provider
// versions that were published too recently.
package main

import (
	"os"

	"github.com/amjadiqbal/coolinit/internal/cooldown"
)

// version is set at release time with -ldflags.
var version = ""

func main() {
	app := cooldown.App{
		Version: version,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	}
	os.Exit(app.Main(os.Args[1:]))
}
