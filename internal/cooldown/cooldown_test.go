package cooldown

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseAge(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 7 * day, "2w": 14 * day, "36h": 36 * time.Hour, "0d": 0, "90m": 90 * time.Minute} {
		if got, err := ParseAge(in); err != nil || got != want {
			t.Errorf("ParseAge(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "7", "-1d", "-5h", "1.5d", "d", "99999d", "week"} {
		if got, err := ParseAge(in); err == nil {
			t.Errorf("ParseAge(%q) = %v, want an error", in, got)
		}
	}
}

func TestJudge(t *testing.T) {
	now := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
	tf := Address{"registry.terraform.io", "hashicorp", "aws"}
	private := Address{"registry.example.com", "hashicorp", "aws"}
	cases := []struct {
		name      string
		addr      Address
		allow     string
		published time.Time
		want      Status
	}{
		{"old enough", tf, "", now.Add(-7 * day), StatusOK},
		{"one second short", tf, "", now.Add(-7*day + time.Second), StatusTooNew},
		{"future date", tf, "", now.Add(day), StatusTooNew},
		{"no date", tf, "", time.Time{}, StatusUnknown},
		{"allowed version", tf, "hashicorp/aws@6.0.0", now, StatusAllowed},
		{"other version allowed", tf, "hashicorp/aws@6.0.1", now, StatusTooNew},
		{"allowed provider", tf, "hashicorp/aws", time.Time{}, StatusAllowed},
		{"allowed namespace", tf, "hashicorp/*", now, StatusAllowed},
		{"other provider allowed", tf, "hashicorp/google", now, StatusTooNew},
		{"short form covers public registries only", private, "hashicorp/aws", now, StatusTooNew},
		{"host named", private, "registry.example.com/hashicorp/*", now, StatusAllowed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Policy{MinAge: 7 * day, Now: now}
			if c.allow != "" {
				p.Allow = []Exception{must(ParseException(c.allow))}
			}
			if got := p.Judge(c.addr, "6.0.0", c.published); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

func TestParseExceptionRejects(t *testing.T) {
	for _, in := range []string{"", "aws", "hashicorp/aws@", "hashicorp/aws@latest", "a/b/c/d", "*/hashicorp/aws", `x"/y`, "a/"} {
		if e, err := ParseException(in); err == nil {
			t.Errorf("ParseException(%q) = %+v, want an error", in, e)
		}
	}
}

func lock(t *testing.T, entries ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("# This file is maintained automatically.\n")
	for i := 0; i < len(entries); i += 2 {
		b.WriteString("provider \"" + entries[i] + "\" {\n  version     = \"" + entries[i+1] + "\"\n  constraints = \">= 1.0.0\"\n  hashes = [\n    \"h1:abc=\",\n  ]\n}\n")
	}
	write(t, ".terraform.lock.hcl", b.String())
}

func TestCheckJSON(t *testing.T) {
	t.Chdir(filepath.Join(isolate(t), "work"))
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {
		{version: "1.0.0", published: ago(30 * day)}, {version: "1.1.0", published: ago(time.Hour)}, {version: "1.2.0"},
	}})
	lock(t,
		"registry.terraform.io/acme/thing", "1.0.0",
		"registry.opentofu.org/acme/thing", "1.1.0",
		"registry.terraform.io/acme/thing", "1.2.0",
		"registry.terraform.io/acme/thing", "5.0.0",
		"registry.terraform.io/acme/gone", "1.0.0",
		"registry.example.com/acme/thing", "1.0.0",
	)
	code, out := coolinit(f, "check", "--json")
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	var report struct {
		OK        bool
		Providers []Result
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	want := []Status{StatusOK, StatusTooNew, StatusUnknown, StatusUnknown, StatusUnknown, StatusUnknown}
	if report.OK || len(report.Providers) != len(want) {
		t.Fatalf("unexpected report\n%s", out)
	}
	for i, r := range report.Providers {
		if r.Status != want[i] {
			t.Errorf("entry %d is %s, want %s", i, r.Status, want[i])
		}
		if r.Status == StatusUnknown && r.Reason == "" {
			t.Errorf("entry %d has no reason", i)
		}
	}

	lock(t, "registry.terraform.io/acme/thing", "1.0.0")
	if code, out := coolinit(f, "check"); code != 0 {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestCheckFailsClosed(t *testing.T) {
	t.Chdir(filepath.Join(isolate(t), "work"))
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {{version: "1.0.0", published: ago(30 * day)}}})
	if code, _ := coolinit(f, "check"); code != 2 {
		t.Errorf("missing lock file: exit %d, want 2", code)
	}
	write(t, ".terraform.lock.hcl", "provider {")
	if code, _ := coolinit(f, "check"); code != 2 {
		t.Errorf("broken lock file: exit %d, want 2", code)
	}
	lock(t, "registry.terraform.io/acme/thing", "1.0.0")
	f.mu.Lock()
	f.datesDown = true
	f.mu.Unlock()
	if code, out := coolinit(f, "check"); code != 2 {
		t.Errorf("registry down: exit %d, want 2\n%s", code, out)
	}
}

func TestProxyRefusesDirectDownload(t *testing.T) {
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {
		{version: "1.0.0", published: ago(30 * day)}, {version: "1.1.0", published: ago(time.Hour)},
	}})
	p := &Proxy{Registries: f.registries(), Client: &Client{HTTP: http.DefaultClient}, Policy: Policy{MinAge: 7 * day, Now: time.Now()}}
	s := httptest.NewServer(p.Handler())
	defer s.Close()
	for path, want := range map[string]int{
		"/registry.terraform.io/v1/providers/acme/thing/1.0.0/download/linux/amd64":  200,
		"/registry.terraform.io/v1/providers/acme/thing/1.1.0/download/linux/amd64":  403,
		"/registry.terraform.io/v1/providers/acme/thing/7.0.0/download/linux/amd64":  403,
		"/registry.terraform.io/v1/providers/acme/thing/1.0.0/download/%2e%2e/amd64": 400,
		"/registry.terraform.io/v1/providers/acme/none/versions":                     404,
		"/registry.example.com/v1/providers/acme/thing/versions":                     404,
		"/registry.terraform.io/v1/modules/acme/thing/aws/versions":                  404,
	} {
		resp, err := http.Get(s.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, resp.StatusCode, want)
		}
		if want == 200 && !strings.Contains(string(body), `"download_url":"`+f.URL+"/files/") {
			t.Errorf("relative link was not resolved against the registry: %s", body)
		}
	}
	resp, err := http.Get(s.URL + "/registry.opentofu.org/v1/providers/acme/thing/versions")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if s := string(body); strings.Contains(s, "1.1.0") || !strings.Contains(s, "1.0.0") || !strings.Contains(s, "kept as is") {
		t.Errorf("unexpected filtered list: %s", s)
	}
}

func TestUserConfig(t *testing.T) {
	hosts := []string{"registry.terraform.io", "registry.opentofu.org"}
	dir := t.TempDir()
	read := func(name, text string) (string, error) {
		path := filepath.Join(dir, name)
		write(t, path, text)
		return readConfig(path, hosts)
	}
	for name, text := range map[string]string{
		"installation.tfrc": "provider_installation {\n  direct {}\n}\n",
		"attribute.tfrc":    "provider_installation = {}\n",
		"host.tfrc":         "host \"registry.terraform.io\" {\n  services = {}\n}\n",
		"broken.tfrc":       "provider_installation {",
		"other.tfrc.json":   `{"provider_installation":{"direct":{}}}`,
		"helper.tfrc.json":  `{"credentials":{"example.com":{"token":"a","extra":"b"}}}`,
		"quoting.tfrc.json": `{"credentials":{"example.com":{"token":"a\"}\nhost"}}}`,
	} {
		if out, err := read(name, text); err == nil {
			t.Errorf("%s was accepted: %q", name, out)
		}
	}
	if out, err := read("host2.tfrc", "host \"example.com\" {\n  services = {}\n}\n"); err != nil || !strings.Contains(out, "example.com") {
		t.Errorf("unrelated host block: %q, %v", out, err)
	}
	out, err := read("credentials.tfrc.json", `{"credentials":{"app.terraform.io":{"token":"abc.def"}}}`)
	if err != nil || out != "credentials \"app.terraform.io\" {\n  token = \"abc.def\"\n}\n" {
		t.Errorf("credentials: %q, %v", out, err)
	}
}

func TestConfigPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("covers the Unix locations")
	}
	home := isolate(t)
	write(t, filepath.Join(home, ".terraformrc"), "disable_checkpoint = true\n")
	write(t, filepath.Join(home, ".tofurc"), "plugin_cache_dir = \"/x\"\n")
	if err := os.Mkdir(filepath.Join(home, ".terraform.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".terraform.d", "credentials.tfrc.json"), `{"credentials":{"app.terraform.io":{"token":"t"}}}`)
	for command, want := range map[string]string{"/usr/bin/terraform": "disable_checkpoint", "tofu": "plugin_cache_dir", "terragrunt": "plugin_cache_dir"} {
		out, err := userConfig(command, nil)
		if err != nil || !strings.Contains(out, want) || !strings.Contains(out, "app.terraform.io") {
			t.Errorf("%s: %q, %v", command, out, err)
		}
	}
}

func TestCooldownConfigExceptions(t *testing.T) {
	regs := PublicRegistries()
	out, err := cooldownConfig("http://127.0.0.1:1", regs, []Exception{must(ParseException("registry.example.com/acme/*")), must(ParseException("hashicorp/aws"))})
	if err != nil || !strings.Contains(out, `include = ["registry.terraform.io/*/*", "registry.opentofu.org/*/*", "registry.example.com/acme/*"]`) {
		t.Errorf("%s, %v", out, err)
	}
	for _, bad := range []string{"registry.example.com/acme/thing@1.0.0", "registry.example.com/*/thing"} {
		if _, err := cooldownConfig("http://127.0.0.1:1", regs, []Exception{must(ParseException(bad))}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	isolate(t)
	f := newFakeRegistry(t, nil)
	for _, args := range [][]string{{}, {"nope"}, {"run"}, {"run", "--", "no-such-command-here"}, {"check", "--min-age", "soon"}, {"run", "--allow", "x", "--", "tofu"}} {
		if code, _ := coolinit(f, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
