package cooldown

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// These tests run the real terraform and tofu binaries against a fake registry.
// A missing binary skips them, unless COOLINIT_E2E=require (as in CI).

var tools = []string{"terraform", "tofu"}

func forEachTool(t *testing.T, test func(t *testing.T, tool string)) {
	for _, tool := range tools {
		t.Run(tool, func(t *testing.T) {
			if _, err := exec.LookPath(tool); err != nil {
				if os.Getenv("COOLINIT_E2E") == "require" {
					t.Fatal(err)
				}
				t.Skip(tool + " is not installed")
			}
			home := isolate(t)
			t.Chdir(filepath.Join(home, "work"))
			test(t, tool)
		})
	}
}

// isolate gives the test an empty home directory and no inherited settings.
func isolate(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"TF_CLI_CONFIG_FILE", "TERRAFORM_CONFIG", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
		"TF_PLUGIN_CACHE_DIR", "TF_CLI_ARGS", "TF_CLI_ARGS_init", "COOLINIT_MIN_AGE", "COOLINIT_ALLOW"} {
		t.Setenv(k, "")
	}
	t.Setenv("CHECKPOINT_DISABLE", "1")
	return home
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func requireProvider(t *testing.T, source, constraint string) {
	t.Helper()
	write(t, "main.tf", fmt.Sprintf("terraform {\n  required_providers {\n    thing = {\n      source  = %q\n      version = %q\n    }\n  }\n}\n", source, constraint))
}

func coolinit(f *fakeRegistry, args ...string) (code int, out string) {
	var buf bytes.Buffer
	app := App{Version: "test", Registries: f.registries(), Stdin: strings.NewReader(""), Stdout: &buf, Stderr: &buf}
	code = app.Main(args)
	return code, buf.String()
}

// expect checks the exit code and that the output contains each text,
// ignoring how the CLI wraps its lines.
func expect(t *testing.T, code, want int, out string, texts ...string) {
	t.Helper()
	if code != want {
		t.Fatalf("exit %d, want %d\n%s", code, want, out)
	}
	flat := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "|", " ").Replace(out)), " ")
	for _, s := range texts {
		if !strings.Contains(flat, s) {
			t.Fatalf("output lacks %q\n%s", s, out)
		}
	}
}

func installed(t *testing.T, version string) bool {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(".terraform", "providers", "*", "acme", "thing", version, runtime.GOOS+"_"+runtime.GOARCH))
	if err != nil {
		t.Fatal(err)
	}
	return len(m) == 1
}

func TestInitSkipsTooNewVersion(t *testing.T) {
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {
		{version: "1.1.0", published: ago(2 * day)},
		{version: "1.0.0", published: ago(30 * day)},
	}})
	forEachTool(t, func(t *testing.T, tool string) {
		requireProvider(t, "acme/thing", ">= 1.0.0")
		code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 0, out, "Installed acme/thing v1.0.0", "signed, key ID", "held back", "acme/thing 1.1.0 (published 2d ago")
		if !installed(t, "1.0.0") || installed(t, "1.1.0") {
			t.Fatal("wrong version installed")
		}
		// An upgrade obeys the cooldown too, and a shorter one lets it through.
		code, out = coolinit(f, "run", "--", tool, "init", "-no-color", "-upgrade")
		expect(t, code, 0, out, "held back")
		code, out = coolinit(f, "run", "--min-age", "1d", "--", tool, "init", "-no-color", "-upgrade")
		expect(t, code, 0, out, "Installed acme/thing v1.1.0", "signed, key ID")

		// The lock file now has the new version: check and run both refuse it.
		code, out = coolinit(f, "check")
		expect(t, code, 1, out, "TOO NEW", "1 checked, 1 refused (minimum age 7d)")
		code, out = coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 1, out, "no longer available", "held back")
	})
}

func TestInitFailsWhenOnlyTooNewVersionsMatch(t *testing.T) {
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {
		{version: "1.1.0", published: ago(2 * day)},
		{version: "1.0.0", published: ago(30 * day)},
	}})
	forEachTool(t, func(t *testing.T, tool string) {
		requireProvider(t, "acme/thing", "1.1.0")
		code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 1, out, "held back")
		if installed(t, "1.1.0") {
			t.Fatal("too-new version was installed")
		}
		code, out = coolinit(f, "run", "--allow", "acme/thing@1.1.0", "--", tool, "init", "-no-color")
		expect(t, code, 0, out, "Installed acme/thing v1.1.0", "signed, key ID")
	})
}

func TestInitRefusesUnknownDate(t *testing.T) {
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {{version: "1.0.0"}}})
	forEachTool(t, func(t *testing.T, tool string) {
		requireProvider(t, "acme/thing", ">= 1.0.0")
		code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 1, out, "acme/thing 1.0.0 (no publish date)")
	})
}

func TestInitStillVerifiesSignatureAndChecksum(t *testing.T) {
	for name, v := range map[string]fakeVersion{
		"signature": {version: "1.0.0", published: ago(30 * day), badSig: true},
		"checksum":  {version: "1.0.0", published: ago(30 * day), badZip: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {v}})
			forEachTool(t, func(t *testing.T, tool string) {
				requireProvider(t, "acme/thing", ">= 1.0.0")
				code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
				expect(t, code, 1, out, name)
				if installed(t, "1.0.0") {
					t.Fatal("tampered provider was installed")
				}
			})
		})
	}
}

func TestInitBlocksOtherRegistries(t *testing.T) {
	f := newFakeRegistry(t, nil)
	forEachTool(t, func(t *testing.T, tool string) {
		requireProvider(t, "registry.example.com/acme/thing", ">= 1.0.0")
		code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 1, out, "registry.example.com/acme/thing")
		if strings.Contains(out, "no such host") {
			t.Fatalf("the blocked registry was contacted\n%s", out)
		}
	})
}

func TestInitKeepsUserConfig(t *testing.T) {
	f := newFakeRegistry(t, map[string][]fakeVersion{"acme/thing": {{version: "1.0.0", published: ago(30 * day)}}})
	forEachTool(t, func(t *testing.T, tool string) {
		home := filepath.Dir(must(os.Getwd()))
		cache := filepath.Join(home, "cache")
		if err := os.Mkdir(cache, 0o755); err != nil {
			t.Fatal(err)
		}
		rc := filepath.Join(home, "custom.tfrc")
		write(t, rc, fmt.Sprintf("plugin_cache_dir = %q\n", filepath.ToSlash(cache)))
		t.Setenv("TF_CLI_CONFIG_FILE", rc)
		requireProvider(t, "acme/thing", ">= 1.0.0")
		code, out := coolinit(f, "run", "--", tool, "init", "-no-color")
		expect(t, code, 0, out)
		if m, _ := filepath.Glob(filepath.Join(cache, "*", "acme", "thing", "1.0.0")); len(m) != 1 {
			t.Fatal("plugin_cache_dir from the user's config was not used")
		}
	})
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
