package cooldown

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Proxy answers the provider registry protocol on loopback. It removes versions
// the policy refuses and passes everything else through, including the checksum,
// signature and signing key details, so the CLI still verifies signatures itself.
type Proxy struct {
	Registries []Registry
	Client     *Client
	Policy     Policy

	mu   sync.Mutex
	held map[Address]map[string]heldVersion
}

type heldVersion struct {
	Status    Status
	Published time.Time
}

// Held is a version the proxy kept back during a run.
type Held struct {
	Address   Address
	Version   string
	Status    Status
	Published time.Time
}

var segment = regexp.MustCompile(`^[0-9A-Za-z]([0-9A-Za-z._+-]*[0-9A-Za-z])?$`)

// Handler serves /<registry host>/v1/providers/...
func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{host}/v1/providers/{ns}/{type}/versions", p.versions)
	mux.HandleFunc("GET /{host}/v1/providers/{ns}/{type}/{version}/download/{os}/{arch}", p.download)
	return mux
}

func (p *Proxy) load(w http.ResponseWriter, r *http.Request) (Registry, Address, *VersionList, bool) {
	for _, name := range []string{"ns", "type", "version", "os", "arch"} {
		if v := r.PathValue(name); v != "" && !segment.MatchString(v) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return Registry{}, Address{}, nil, false
		}
	}
	var reg Registry
	for _, candidate := range p.Registries {
		if candidate.Host == r.PathValue("host") {
			reg = candidate
		}
	}
	a, err := ParseAddress(r.PathValue("host") + "/" + r.PathValue("ns") + "/" + r.PathValue("type"))
	if reg.Host == "" || err != nil {
		http.NotFound(w, r)
		return Registry{}, Address{}, nil, false
	}
	list, err := p.Client.Versions(r.Context(), reg, a)
	if err != nil {
		upstreamError(w, err)
		return Registry{}, Address{}, nil, false
	}
	return reg, a, list, true
}

func upstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, errNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.Error(w, "coolinit: "+err.Error(), http.StatusBadGateway)
}

// judge applies the policy and remembers refusals for the final report.
func (p *Proxy) judge(a Address, list *VersionList, version string) bool {
	published := list.Published(version)
	status := p.Policy.Judge(a, version, published)
	if status.Passes() {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = map[Address]map[string]heldVersion{}
	}
	if p.held[a] == nil {
		p.held[a] = map[string]heldVersion{}
	}
	p.held[a][version] = heldVersion{status, published}
	return false
}

// Held lists what was kept back, by provider and then newest first.
func (p *Proxy) Held() []Held {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Held
	for a, versions := range p.held {
		for v, h := range versions {
			out = append(out, Held{a, v, h.Status, h.Published})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Address != out[j].Address {
			return out[i].Address.String() < out[j].Address.String()
		}
		if !out[i].Published.Equal(out[j].Published) {
			return out[i].Published.After(out[j].Published)
		}
		return out[i].Version > out[j].Version
	})
	return out
}

func (p *Proxy) versions(w http.ResponseWriter, r *http.Request) {
	_, a, list, ok := p.load(w, r)
	if !ok {
		return
	}
	body, err := list.Filter(func(v string) bool { return p.judge(a, list, v) })
	if err != nil {
		upstreamError(w, err)
		return
	}
	writeJSON(w, body)
}

func (p *Proxy) download(w http.ResponseWriter, r *http.Request) {
	reg, a, list, ok := p.load(w, r)
	if !ok {
		return
	}
	version := r.PathValue("version")
	if !p.judge(a, list, version) {
		http.Error(w, fmt.Sprintf("coolinit: %s %s is held back by the cooldown", a, version), http.StatusForbidden)
		return
	}
	u := reg.ProvidersURL + url.PathEscape(a.Namespace) + "/" + url.PathEscape(a.Type) + "/" + url.PathEscape(version) +
		"/download/" + url.PathEscape(r.PathValue("os")) + "/" + url.PathEscape(r.PathValue("arch"))
	body, err := p.Client.get(r.Context(), u)
	if err == nil {
		body, err = absoluteURLs(body, u)
	}
	if err != nil {
		upstreamError(w, err)
		return
	}
	writeJSON(w, body)
}

// absoluteURLs resolves the package links against the registry's own address,
// because the protocol lets them be relative and the CLI would otherwise
// resolve them against this proxy.
func absoluteURLs(body []byte, base string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"download_url", "shasums_url", "shasums_signature_url"} {
		var link string
		if raw, ok := doc[key]; !ok || json.Unmarshal(raw, &link) != nil || link == "" {
			continue
		}
		resolved, err := baseURL.Parse(link)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		if doc[key], err = json.Marshal(resolved.String()); err != nil {
			return nil, err
		}
	}
	return json.Marshal(doc)
}

func writeJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}
