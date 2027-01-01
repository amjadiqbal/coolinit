// Package cooldown implements the coolinit command.
package cooldown

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"
)

const usage = `coolinit refuses Terraform and OpenTofu provider versions that are too new.

Usage:
  coolinit run   [flags] -- <command> [args]   run a command with the cooldown enforced
  coolinit check [flags] [lock file ...]       check the ages in .terraform.lock.hcl
  coolinit version

Flags:
  --min-age AGE     smallest accepted age, such as 7d, 2w or 36h (default 7d,
                    or COOLINIT_MIN_AGE)
  --allow PROVIDER  exempt [host/]namespace/type[@version]; repeatable (also
                    COOLINIT_ALLOW, separated by commas)
  --json            check only: print the result as JSON

Exit codes:
  check: 0 all old enough, 1 something refused, 2 could not check
  run:   the exit code of the command, or 2 if it could not be started

Example:
  coolinit run --min-age 7d -- terraform init -upgrade
`

// witnessCommand is internal: see signals_unix.go.
const witnessCommand = "internal-signal-witness"

// App holds what the command needs from its surroundings.
type App struct {
	Version        string
	Registries     []Registry // defaults to PublicRegistries
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// Main runs the command and returns its exit code.
func (app App) Main(args []string) int {
	if app.Registries == nil {
		app.Registries = PublicRegistries()
	}
	if app.Version == "" {
		app.Version = "dev"
		if info, ok := debug.ReadBuildInfo(); ok && strings.HasPrefix(info.Main.Version, "v") {
			app.Version = strings.TrimPrefix(info.Main.Version, "v")
		}
	}
	if len(args) == 0 {
		fmt.Fprint(app.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "check":
		return app.check(args[1:])
	case "run":
		return app.run(args[1:])
	case witnessCommand:
		return witness(app.Stdin, app.Stdout)
	case "version", "--version", "-v":
		fmt.Fprintln(app.Stdout, "coolinit", app.Version)
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(app.Stdout, usage)
		return 0
	}
	return app.fail(fmt.Errorf("unknown command %q; see coolinit help", args[0]))
}

func (app App) fail(err error) int {
	fmt.Fprintln(app.Stderr, "coolinit:", err)
	return 2
}

func (app App) client() *Client {
	return &Client{
		HTTP:      &http.Client{Timeout: 30 * time.Second},
		UserAgent: "coolinit/" + app.Version,
	}
}

// parse reads the shared flags. A non-negative code means stop with it.
func (app App) parse(name string, args []string, asJSON *bool) (rest []string, p Policy, code int) {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	age := os.Getenv("COOLINIT_MIN_AGE")
	if age == "" {
		age = "7d"
	}
	flags.StringVar(&age, "min-age", age, "")
	allow := strings.FieldsFunc(os.Getenv("COOLINIT_ALLOW"), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	flags.Func("allow", "", func(s string) error { allow = append(allow, s); return nil })
	if asJSON != nil {
		flags.BoolVar(asJSON, "json", false, "")
	}
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(app.Stdout, usage)
		return nil, p, 0
	}
	if err != nil {
		return nil, p, app.fail(err)
	}
	p.Now = time.Now()
	if p.MinAge, err = ParseAge(age); err != nil {
		return nil, p, app.fail(err)
	}
	for _, s := range allow {
		e, err := ParseException(s)
		if err != nil {
			return nil, p, app.fail(err)
		}
		p.Allow = append(p.Allow, e)
	}
	return flags.Args(), p, -1
}

// Result is one line of a check report.
type Result struct {
	LockFile    string     `json:"lock_file"`
	Provider    string     `json:"provider"`
	Version     string     `json:"version"`
	Status      Status     `json:"status"`
	PublishedAt *time.Time `json:"published_at"`
	AgeHours    *int       `json:"age_hours"`
	EligibleAt  *time.Time `json:"eligible_at"`
	Reason      string     `json:"reason,omitempty"`
}

func (app App) check(args []string) int {
	var asJSON bool
	files, policy, code := app.parse("check", args, &asJSON)
	if code >= 0 {
		return code
	}
	if len(files) == 0 {
		files = []string{".terraform.lock.hcl"}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	client := app.client()
	ok := true
	results := []Result{}
	for _, file := range files {
		locked, err := ReadLockFile(file)
		if err != nil {
			return app.fail(err)
		}
		for _, l := range locked {
			r, err := app.checkOne(ctx, client, policy, l)
			if err != nil {
				return app.fail(err)
			}
			r.LockFile = file
			ok = ok && r.Status.Passes()
			results = append(results, r)
		}
	}
	if asJSON {
		enc := json.NewEncoder(app.Stdout)
		enc.SetIndent("", "  ")
		err := enc.Encode(struct {
			OK            bool      `json:"ok"`
			CheckedAt     time.Time `json:"checked_at"`
			MinAgeSeconds int64     `json:"min_age_seconds"`
			Providers     []Result  `json:"providers"`
		}{ok, policy.Now.UTC(), int64(policy.MinAge.Seconds()), results})
		if err != nil {
			return app.fail(err)
		}
	} else {
		app.printResults(results, policy)
	}
	if !ok {
		return 1
	}
	return 0
}

func (app App) checkOne(ctx context.Context, client *Client, policy Policy, l Locked) (Result, error) {
	r := Result{Provider: l.Address.String(), Version: l.Version}
	r.Status = policy.Judge(l.Address, l.Version, time.Time{})
	var reg *Registry
	for i := range app.Registries {
		if app.Registries[i].Host == l.Address.Host {
			reg = &app.Registries[i]
		}
	}
	if reg == nil {
		r.Reason = "coolinit cannot read publish dates from " + l.Address.Host
		return r, nil
	}
	list, err := client.Versions(ctx, *reg, l.Address)
	if errors.Is(err, errNotFound) {
		r.Reason = "the registry does not list this provider"
		return r, nil
	}
	if err != nil {
		return r, err
	}
	published := list.Published(l.Version)
	r.Status = policy.Judge(l.Address, l.Version, published)
	if published.IsZero() {
		r.Reason = "the registry gives no publish date for this version"
		if !list.Has(l.Version) {
			r.Reason = "the registry does not list this version"
		}
		return r, nil
	}
	published = published.UTC()
	age := int(policy.Now.Sub(published).Hours())
	eligible := published.Add(policy.MinAge)
	r.PublishedAt, r.AgeHours, r.EligibleAt = &published, &age, &eligible
	return r, nil
}

func (app App) printResults(results []Result, policy Policy) {
	refused := 0
	labels := map[Status]string{StatusOK: "ok", StatusTooNew: "TOO NEW", StatusUnknown: "UNKNOWN", StatusAllowed: "allowed"}
	for _, r := range results {
		if !r.Status.Passes() {
			refused++
		}
		detail := r.Reason
		if r.PublishedAt != nil {
			detail = fmt.Sprintf("published %s (%s)", r.PublishedAt.Format("2006-01-02 15:04 MST"), formatAge(policy.Now.Sub(*r.PublishedAt)))
			if r.Status == StatusTooNew {
				detail += ", old enough on " + r.EligibleAt.Format("2006-01-02 15:04 MST")
			}
		}
		fmt.Fprintf(app.Stdout, "%-8s %s %s  %s\n", labels[r.Status], r.Provider, r.Version, detail)
	}
	fmt.Fprintf(app.Stdout, "%d checked, %d refused (minimum age %s)\n", len(results), refused, formatAge(policy.MinAge))
}

func (app App) run(args []string) int {
	command, policy, code := app.parse("run", args, nil)
	if code >= 0 {
		return code
	}
	if len(command) == 0 {
		return app.fail(errors.New("no command given; try: coolinit run -- terraform init"))
	}
	path, err := exec.LookPath(command[0])
	if err != nil {
		return app.fail(err)
	}

	hosts := make([]string, len(app.Registries))
	for i, r := range app.Registries {
		hosts[i] = r.Host
	}
	config, err := userConfig(command[0], hosts)
	if err != nil {
		return app.fail(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return app.fail(err)
	}
	ours, err := cooldownConfig("http://"+listener.Addr().String(), app.Registries, policy.Allow)
	if err != nil {
		listener.Close()
		return app.fail(err)
	}

	proxy := &Proxy{Registries: app.Registries, Client: app.client(), Policy: policy}
	server := &http.Server{Handler: proxy.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	// From here on a signal must not end coolinit before it has cleaned up.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, forwarded...)
	defer signal.Stop(signals)
	relay, err := startRelay()
	if err != nil {
		return app.fail(err)
	}
	defer relay.close()

	// The directory is private (0700) because the file may carry credentials.
	dir, err := os.MkdirTemp("", "coolinit-")
	if err != nil {
		return app.fail(err)
	}
	defer os.RemoveAll(dir)
	configFile := filepath.Join(dir, "cli.tfrc")
	if err := os.WriteFile(configFile, []byte(config+ours), 0o600); err != nil {
		return app.fail(err)
	}

	cmd := exec.Command(path, command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = app.Stdin, app.Stdout, app.Stderr
	cmd.Env = append(os.Environ(), "TF_CLI_CONFIG_FILE="+configFile)

	if len(signals) > 0 {
		return 1 // stopped before the command started
	}
	if err := cmd.Start(); err != nil {
		return app.fail(err)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-signals:
				relay.pass(s, cmd.Process)
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)

	app.reportHeld(proxy.Held(), policy)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() < 0 {
			return 1 // killed by a signal
		}
		return exit.ExitCode()
	}
	if err != nil {
		return app.fail(err)
	}
	return 0
}

const maxHeldLines = 5

func (app App) reportHeld(held []Held, policy Policy) {
	perProvider := map[Address]int{}
	for _, h := range held {
		perProvider[h.Address]++
		if perProvider[h.Address] > maxHeldLines {
			continue
		}
		why := "no publish date"
		if h.Status == StatusTooNew {
			why = fmt.Sprintf("published %s ago, old enough on %s",
				formatAge(policy.Now.Sub(h.Published)), h.Published.Add(policy.MinAge).UTC().Format("2006-01-02 15:04 MST"))
		}
		fmt.Fprintf(app.Stderr, "coolinit: held back %s %s (%s)\n", h.Address, h.Version, why)
	}
	for a, n := range perProvider {
		if n > maxHeldLines {
			fmt.Fprintf(app.Stderr, "coolinit: held back %d more versions of %s\n", n-maxHeldLines, a)
		}
	}
}
