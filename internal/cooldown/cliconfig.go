package cooldown

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
)

// The CLI reads exactly one file when TF_CLI_CONFIG_FILE is set, so the
// generated file has to carry the user's own settings as well.

// userConfig returns the user's CLI settings as HCL, ready to append to.
func userConfig(command string, hosts []string) (string, error) {
	for _, env := range []string{"TF_CLI_CONFIG_FILE", "TERRAFORM_CONFIG"} {
		if path := os.Getenv(env); path != "" {
			return readConfig(path, hosts)
		}
	}
	file, dir, err := configPaths(command)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	add := func(path string) error {
		text, err := readConfig(path, hosts)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		b.WriteString(text)
		return err
	}
	if err := add(file); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tfrc") || strings.HasSuffix(e.Name(), ".tfrc.json") {
			if err := add(filepath.Join(dir, e.Name())); err != nil {
				return "", err
			}
		}
	}
	return b.String(), nil
}

// configPaths mirrors where each CLI looks for its config file and directory.
func configPaths(command string) (file, dir string, err error) {
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	// Wrappers such as terragrunt could start either CLI, so only a command
	// that is clearly Terraform ignores OpenTofu's own file.
	terraform := strings.HasPrefix(strings.ToLower(filepath.Base(command)), "terraform")

	if runtime.GOOS == "windows" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", "", err
		}
		file = filepath.Join(base, "terraform.rc")
		if tofu := filepath.Join(base, "tofu.rc"); !terraform && exists(tofu) {
			file = tofu
		}
		return file, filepath.Join(base, "terraform.d"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	file, dir = filepath.Join(home, ".terraformrc"), filepath.Join(home, ".terraform.d")
	if terraform {
		return file, dir, nil
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if tofu := filepath.Join(home, ".tofurc"); exists(tofu) {
		file = tofu
	} else if xdg != "" && !exists(file) {
		file = filepath.Join(xdg, "opentofu", "tofurc")
	}
	if xdg != "" && !exists(dir) {
		dir = filepath.Join(xdg, "opentofu")
	}
	return file, dir, nil
}

// readConfig returns one settings file as HCL. It refuses settings that would
// let the CLI install providers without going through the cooldown.
func readConfig(path string, hosts []string) (string, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(path, ".json") {
		return credentialsFromJSON(path, src)
	}
	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		return "", fmt.Errorf("cannot read CLI config: %w", diags)
	}
	body := file.Body.(*hclsyntax.Body)
	conflict := func(what string) error {
		return fmt.Errorf("%s has %s, which decides where providers come from; "+
			"coolinit cannot enforce a cooldown alongside it", path, what)
	}
	if body.Attributes["provider_installation"] != nil || body.Attributes["host"] != nil {
		return "", conflict("a provider_installation or host setting")
	}
	for _, block := range body.Blocks {
		switch block.Type {
		case "provider_installation":
			return "", conflict("a provider_installation block")
		case "host":
			for _, h := range hosts {
				if len(block.Labels) == 0 || strings.EqualFold(block.Labels[0], h) {
					return "", conflict("a host block for " + h)
				}
			}
		}
	}
	return string(src) + "\n", nil
}

// credentialsFromJSON converts the file written by "terraform login".
func credentialsFromJSON(path string, src []byte) (string, error) {
	unsupported := fmt.Errorf("%s: only credentials with a token are supported in JSON config files", path)
	var doc map[string]map[string]map[string]string
	if err := json.Unmarshal(src, &doc); err != nil {
		return "", unsupported
	}
	var lines []string
	for key, hosts := range doc {
		if key != "credentials" {
			return "", unsupported
		}
		for host, values := range hosts {
			token, ok := values["token"]
			if !ok || len(values) != 1 || strings.ContainsAny(token+host, "\"\\\n$%") {
				return "", unsupported
			}
			lines = append(lines, fmt.Sprintf("credentials %q {\n  token = %q\n}\n", host, token))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, ""), nil
}

// cooldownConfig points the protected registries at the proxy and closes every
// other route to a provider, apart from explicitly allowed hosts.
func cooldownConfig(proxyURL string, registries []Registry, allow []Exception) (string, error) {
	var b strings.Builder
	var include []string
	protected := map[string]bool{}
	for _, r := range registries {
		protected[r.Host] = true
		include = append(include, r.Host+"/*/*")
		fmt.Fprintf(&b, "host %q {\n  services = {\n    \"modules.v1\" = %q\n    \"providers.v1\" = %q\n  }\n}\n",
			r.Host, r.ModulesURL, proxyURL+"/"+r.Host+"/v1/providers/")
	}
	for _, e := range allow {
		if e.Host == "" || protected[e.Host] {
			continue
		}
		if e.Version != "" {
			return "", fmt.Errorf("exception for %s/%s/%s: a single version can only be allowed on %s",
				e.Host, e.Namespace, e.Type, strings.Join(include[:len(registries)], " and "))
		}
		if e.Namespace == "*" && e.Type != "*" {
			return "", fmt.Errorf("exception for %s/*/%s: a wildcard namespace needs a wildcard type", e.Host, e.Type)
		}
		include = append(include, e.Host+"/"+e.Namespace+"/"+e.Type)
	}
	b.WriteString("provider_installation {\n  direct {\n    include = [")
	for i, s := range include {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%q", s)
	}
	b.WriteString("]\n  }\n}\n")
	return b.String(), nil
}
