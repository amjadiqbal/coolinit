package cooldown

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Registry is a provider registry whose publish dates coolinit can read.
type Registry struct {
	Host         string
	ProvidersURL string // providers.v1 service, ending in "/"
	ModulesURL   string // modules.v1 service, ending in "/"
	// DatesURL is the base of the registry.terraform.io v2 providers API. When
	// empty, dates come from the "discovered" property in the version list.
	DatesURL string
}

// PublicRegistries are the two registries supported in this version.
func PublicRegistries() []Registry {
	return []Registry{
		{
			Host:         "registry.terraform.io",
			ProvidersURL: "https://registry.terraform.io/v1/providers/",
			ModulesURL:   "https://registry.terraform.io/v1/modules/",
			DatesURL:     "https://registry.terraform.io/v2/providers/",
		},
		{
			Host:         "registry.opentofu.org",
			ProvidersURL: "https://registry.opentofu.org/v1/providers/",
			ModulesURL:   "https://registry.opentofu.org/v1/modules/",
		},
	}
}

func isPublicHost(host string) bool {
	return host == "registry.terraform.io" || host == "registry.opentofu.org"
}

// errNotFound means the registry does not know the provider.
var errNotFound = errors.New("not found in the registry")

const maxResponse = 64 << 20

// Client reads version lists and publish dates, caching each provider.
type Client struct {
	HTTP      *http.Client
	UserAgent string

	mu    sync.Mutex
	cache map[Address]*cachedVersions
}

type cachedVersions struct {
	mu   sync.Mutex
	list *VersionList
}

// VersionList is a registry's answer with a date attached to each version.
type VersionList struct {
	top       map[string]json.RawMessage
	entries   []versionEntry
	published map[string]time.Time
}

type versionEntry struct {
	version string
	raw     json.RawMessage
}

// Has reports whether the registry lists the version.
func (l *VersionList) Has(version string) bool {
	for _, e := range l.entries {
		if e.version == version {
			return true
		}
	}
	return false
}

// Published returns the publish date, or the zero time if it is unknown.
func (l *VersionList) Published(version string) time.Time { return l.published[version] }

// Filter returns the registry's answer without the versions keep rejects.
func (l *VersionList) Filter(keep func(version string) bool) ([]byte, error) {
	kept := []json.RawMessage{}
	for _, e := range l.entries {
		if keep(e.version) {
			kept = append(kept, e.raw)
		}
	}
	versions, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(l.top))
	for k, v := range l.top {
		out[k] = v
	}
	out["versions"] = versions
	return json.Marshal(out)
}

// Versions fetches the version list and dates of one provider.
func (c *Client) Versions(ctx context.Context, r Registry, a Address) (*VersionList, error) {
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[Address]*cachedVersions{}
	}
	slot := c.cache[a]
	if slot == nil {
		slot = &cachedVersions{}
		c.cache[a] = slot
	}
	c.mu.Unlock()

	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.list != nil {
		return slot.list, nil
	}
	list, err := c.fetchVersions(ctx, r, a)
	if err == nil {
		slot.list = list
	}
	return list, err
}

func (c *Client) fetchVersions(ctx context.Context, r Registry, a Address) (*VersionList, error) {
	path := url.PathEscape(a.Namespace) + "/" + url.PathEscape(a.Type)
	body, err := c.get(ctx, r.ProvidersURL+path+"/versions")
	if err != nil {
		return nil, err
	}
	list := &VersionList{published: map[string]time.Time{}}
	var raws []json.RawMessage
	if err := json.Unmarshal(body, &list.top); err != nil {
		return nil, fmt.Errorf("version list of %s: %w", a, err)
	}
	if raw, ok := list.top["versions"]; ok {
		if err := json.Unmarshal(raw, &raws); err != nil {
			return nil, fmt.Errorf("version list of %s: %w", a, err)
		}
	}
	for _, raw := range raws {
		var v struct {
			Version    string `json:"version"`
			Discovered string `json:"discovered"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("version list of %s: %w", a, err)
		}
		version := strings.TrimPrefix(v.Version, "v")
		list.entries = append(list.entries, versionEntry{version, raw})
		if r.DatesURL == "" {
			list.setDate(version, v.Discovered)
		}
	}
	if r.DatesURL == "" {
		return list, nil
	}

	body, err = c.get(ctx, r.DatesURL+path+"?include=provider-versions")
	if errors.Is(err, errNotFound) {
		return list, nil // no dates: every version is unknown, so refused
	}
	if err != nil {
		return nil, fmt.Errorf("publish dates of %s: %w", a, err)
	}
	var doc struct {
		Included []struct {
			Type       string `json:"type"`
			Attributes struct {
				Version   string `json:"version"`
				Published string `json:"published-at"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("publish dates of %s: %w", a, err)
	}
	for _, v := range doc.Included {
		if v.Type == "provider-versions" {
			list.setDate(strings.TrimPrefix(v.Attributes.Version, "v"), v.Attributes.Published)
		}
	}
	return list, nil
}

// setDate records a date, keeping the newest if the registry repeats a version.
func (l *VersionList) setDate(version, value string) {
	t, err := time.Parse(time.RFC3339, value)
	if err == nil && t.After(l.published[version]) {
		l.published[version] = t
	}
}

// get fetches a URL, retrying brief failures.
func (c *Client) get(ctx context.Context, u string) ([]byte, error) {
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		var body []byte
		var retry bool
		body, retry, err = c.getOnce(ctx, u)
		if err == nil || !retry {
			return body, err
		}
	}
	return nil, err
}

func (c *Client) getOnce(ctx context.Context, u string) (body []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, false, errNotFound
	case resp.StatusCode != http.StatusOK:
		transient := resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
		return nil, transient, fmt.Errorf("%s answered %s", req.URL.Host, resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err == nil && len(body) > maxResponse {
		return nil, false, fmt.Errorf("%s sent an oversized answer", req.URL.Host)
	}
	return body, true, err
}
