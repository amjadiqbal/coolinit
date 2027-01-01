package cooldown

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Address is a fully qualified provider source address.
type Address struct {
	Host, Namespace, Type string
}

func (a Address) String() string { return a.Host + "/" + a.Namespace + "/" + a.Type }

// ParseAddress reads "host/namespace/type" as written in a lock file.
func ParseAddress(s string) (Address, error) {
	parts := strings.Split(strings.ToLower(s), "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Address{}, fmt.Errorf("%q is not a provider address (want host/namespace/type)", s)
	}
	return Address{parts[0], parts[1], parts[2]}, nil
}

// Exception exempts matching providers from the cooldown. Empty Host means
// either public registry; empty Version means every version.
type Exception struct {
	Host, Namespace, Type, Version string
}

var exceptionPart = regexp.MustCompile(`^(\*|[0-9a-z]([0-9a-z._:-]*[0-9a-z])?)$`)
var versionPart = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

// ParseException reads [host/]namespace/type[@version]. Each address part may be "*".
func ParseException(s string) (Exception, error) {
	addr, version, hasVersion := strings.Cut(strings.TrimSpace(s), "@")
	version = strings.TrimPrefix(version, "v")
	parts := strings.Split(strings.ToLower(addr), "/")
	bad := fmt.Errorf("exception %q: want [host/]namespace/type[@version], for example hashicorp/aws@6.73.1", s)
	if len(parts) < 2 || len(parts) > 3 || (hasVersion && !versionPart.MatchString(version)) {
		return Exception{}, bad
	}
	for _, p := range parts {
		if !exceptionPart.MatchString(p) {
			return Exception{}, bad
		}
	}
	e := Exception{Version: version}
	if len(parts) == 3 {
		if parts[0] == "*" {
			return Exception{}, fmt.Errorf("exception %q: the host cannot be a wildcard", s)
		}
		e.Host, parts = parts[0], parts[1:]
	}
	e.Namespace, e.Type = parts[0], parts[1]
	return e, nil
}

func (e Exception) matches(a Address, version string) bool {
	part := func(pattern, v string) bool { return pattern == "*" || pattern == v }
	host := e.Host == a.Host || (e.Host == "" && isPublicHost(a.Host))
	return host && part(e.Namespace, a.Namespace) && part(e.Type, a.Type) &&
		(e.Version == "" || e.Version == version)
}

// Status is the outcome of judging one provider version.
type Status string

const (
	StatusOK      Status = "ok"
	StatusTooNew  Status = "too_new"
	StatusUnknown Status = "unknown_date"
	StatusAllowed Status = "allowed"
)

// Policy decides which versions may be installed.
type Policy struct {
	MinAge time.Duration
	Allow  []Exception
	Now    time.Time
}

// Judge rates one version. A zero published time means the date is unknown,
// which is refused unless an exception covers it.
func (p Policy) Judge(a Address, version string, published time.Time) Status {
	for _, e := range p.Allow {
		if e.matches(a, version) {
			return StatusAllowed
		}
	}
	switch {
	case published.IsZero():
		return StatusUnknown
	case p.Now.Sub(published) < p.MinAge:
		return StatusTooNew
	}
	return StatusOK
}

// Passes reports whether a version with this status may be installed.
func (s Status) Passes() bool { return s == StatusOK || s == StatusAllowed }

// ParseAge accepts whole days and weeks ("7d", "2w") and Go durations ("36h").
func ParseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	for suffix, unit := range map[string]time.Duration{"d": 24 * time.Hour, "w": 7 * 24 * time.Hour} {
		if n, ok := strings.CutSuffix(s, suffix); ok {
			if v, err := strconv.ParseUint(n, 10, 16); err == nil && v <= 36500 {
				return time.Duration(v) * unit, nil
			}
			return 0, fmt.Errorf("age %q: want a whole number of days or weeks, such as 7d or 2w", s)
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("age %q: want something like 7d, 2w or 36h", s)
	}
	return d, nil
}

func formatAge(d time.Duration) string {
	if d < 0 {
		return "in the future"
	}
	if d < 48*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}
