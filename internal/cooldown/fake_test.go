package cooldown

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

// fakeRegistry speaks both the protocol and each public registry's way of
// publishing dates, with providers, dates and signatures a test controls.
type fakeRegistry struct {
	*httptest.Server
	key    *openpgp.Entity
	keyPub string

	mu        sync.Mutex
	providers map[string][]fakeVersion // "namespace/type"
	datesDown bool
}

type fakeVersion struct {
	version   string
	published time.Time // zero: the registry gives no date
	badSig    bool
	badZip    bool
}

func newFakeRegistry(t *testing.T, providers map[string][]fakeVersion) *fakeRegistry {
	t.Helper()
	key, err := openpgp.NewEntity("coolinit test", "", "test@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	w, err := armor.Encode(&pub, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Serialize(w); err != nil {
		t.Fatal(err)
	}
	w.Close()
	f := &fakeRegistry{key: key, keyPub: pub.String(), providers: providers}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/providers/{ns}/{type}/versions", f.versions)
	mux.HandleFunc("GET /v1/providers/{ns}/{type}/{version}/download/{os}/{arch}", f.download)
	mux.HandleFunc("GET /v2/providers/{ns}/{type}", f.dates)
	mux.HandleFunc("GET /files/{ns}/{type}/{version}/{file}", f.file)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeRegistry) registries() []Registry {
	return []Registry{
		{Host: "registry.terraform.io", ProvidersURL: f.URL + "/v1/providers/", ModulesURL: f.URL + "/v1/modules/", DatesURL: f.URL + "/v2/providers/"},
		{Host: "registry.opentofu.org", ProvidersURL: f.URL + "/v1/providers/", ModulesURL: f.URL + "/v1/modules/"},
	}
}

func (f *fakeRegistry) find(r *http.Request) []fakeVersion {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providers[r.PathValue("ns")+"/"+r.PathValue("type")]
}

func (f *fakeRegistry) versions(w http.ResponseWriter, r *http.Request) {
	list := f.find(r)
	if list == nil {
		http.NotFound(w, r)
		return
	}
	var items []string
	for _, v := range list {
		discovered := ""
		if !v.published.IsZero() {
			discovered = fmt.Sprintf(`,"discovered":%q`, v.published.Format(time.RFC3339Nano))
		}
		items = append(items, fmt.Sprintf(`{"version":%q,"protocols":["5.0"],"platforms":[{"os":%q,"arch":%q}]%s}`,
			v.version, runtime.GOOS, runtime.GOARCH, discovered))
	}
	fmt.Fprintf(w, `{"versions":[%s],"warnings":["kept as is"]}`, strings.Join(items, ","))
}

func (f *fakeRegistry) dates(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	down := f.datesDown
	f.mu.Unlock()
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	var items []string
	for _, v := range f.find(r) {
		if !v.published.IsZero() {
			items = append(items, fmt.Sprintf(`{"type":"provider-versions","attributes":{"version":%q,"published-at":%q}}`,
				v.version, v.published.Format(time.RFC3339)))
		}
	}
	fmt.Fprintf(w, `{"data":{},"included":[%s]}`, strings.Join(items, ","))
}

func packageName(r *http.Request) string {
	return fmt.Sprintf("terraform-provider-%s_%s_%s_%s.zip", r.PathValue("type"), r.PathValue("version"), runtime.GOOS, runtime.GOARCH)
}

// packageZip is a stand-in for a provider: init installs it but never runs it.
func packageZip(typ, version string) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	name := "terraform-provider-" + typ + "_v" + version
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	h := &zip.FileHeader{Name: name}
	h.SetMode(0o755)
	w, _ := z.CreateHeader(h)
	fmt.Fprintf(w, "fake %s %s", typ, version)
	z.Close()
	return buf.Bytes()
}

func sums(r *http.Request) (sum, file string) {
	h := sha256.Sum256(packageZip(r.PathValue("type"), r.PathValue("version")))
	sum = hex.EncodeToString(h[:])
	return sum, sum + "  " + packageName(r) + "\n"
}

func (f *fakeRegistry) download(w http.ResponseWriter, r *http.Request) {
	sum, _ := sums(r)
	// Relative links are legal in the protocol, so serve them that way.
	base := fmt.Sprintf("/files/%s/%s/%s/", r.PathValue("ns"), r.PathValue("type"), r.PathValue("version"))
	fmt.Fprintf(w, `{"protocols":["5.0"],"os":%q,"arch":%q,"filename":%q,"download_url":%q,"shasums_url":%q,
		"shasums_signature_url":%q,"shasum":%q,"signing_keys":{"gpg_public_keys":[{"key_id":%q,"ascii_armor":%q}]}}`,
		runtime.GOOS, runtime.GOARCH, packageName(r), base+packageName(r), base+"SHA256SUMS", base+"SHA256SUMS.sig", sum,
		f.key.PrimaryKey.KeyIdString(), f.keyPub)
}

func (f *fakeRegistry) file(w http.ResponseWriter, r *http.Request) {
	var v fakeVersion
	for _, candidate := range f.find(r) {
		if candidate.version == r.PathValue("version") {
			v = candidate
		}
	}
	_, shasums := sums(r)
	switch r.PathValue("file") {
	case "SHA256SUMS":
		fmt.Fprint(w, shasums)
	case "SHA256SUMS.sig":
		if v.badSig {
			shasums += "tampered"
		}
		_ = openpgp.DetachSign(w, f.key, strings.NewReader(shasums), nil)
	default:
		body := packageZip(r.PathValue("type"), v.version)
		if v.badZip {
			body = packageZip(r.PathValue("type"), "9.9.9")
		}
		_, _ = w.Write(body)
	}
}

func ago(d time.Duration) time.Time { return time.Now().Add(-d).UTC() }

const day = 24 * time.Hour
