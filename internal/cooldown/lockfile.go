package cooldown

import (
	"fmt"
	"os"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

// Locked is one provider selection recorded in a dependency lock file.
type Locked struct {
	Address Address
	Version string
}

// ReadLockFile returns the provider selections in a .terraform.lock.hcl file.
func ReadLockFile(path string) ([]Locked, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	file, diags := hclsyntax.ParseConfig(src, path, hcl.InitialPos)
	if diags.HasErrors() {
		return nil, diags
	}
	var out []Locked
	for _, block := range file.Body.(*hclsyntax.Body).Blocks {
		if block.Type != "provider" {
			continue
		}
		if len(block.Labels) != 1 {
			return nil, fmt.Errorf("%s: a provider block needs exactly one address", path)
		}
		a, err := ParseAddress(block.Labels[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		attr := block.Body.Attributes["version"]
		if attr == nil {
			return nil, fmt.Errorf("%s: %s has no version", path, a)
		}
		v, diags := attr.Expr.Value(nil)
		if diags.HasErrors() || v.IsNull() || v.Type() != cty.String {
			return nil, fmt.Errorf("%s: %s has an invalid version", path, a)
		}
		out = append(out, Locked{a, strings.TrimPrefix(v.AsString(), "v")})
	}
	return out, nil
}
