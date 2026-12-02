package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRepos(t *testing.T) {
	owner, names, err := parseRepos(" thomwiggers/a,thomwiggers/b.go\nThomWiggers/c ", []string{"thomwiggers"})
	if err != nil || owner != "thomwiggers" || !slices.Equal(names, []string{"a", "b.go", "c"}) {
		t.Fatalf("got %q %q %v", owner, names, err)
	}
	if owner, names, err := parseRepos("", nil); err != nil || owner != "" || names != nil {
		t.Fatalf("empty: %q %q %v", owner, names, err)
	}
	for _, bad := range []string{"a", "a/", "/b", "a/b/c", "a/..", "-a/b", "a/b,c/d"} {
		if _, _, err := parseRepos(bad, nil); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, _, err := parseRepos("x/y", []string{"thomwiggers"}); err == nil {
		t.Error("owner outside allowed_owners accepted")
	}
}

func TestCheckPerms(t *testing.T) {
	g := &GitHubConfig{Permissions: map[string]string{"contents": "write", "issues": "read"}}
	if p, err := g.checkPerms(nil); err != nil || p["contents"] != "write" || p["issues"] != "read" {
		t.Fatalf("default: %v %v", p, err)
	}
	if p, err := g.checkPerms(map[string]string{"contents": "read", "issues": "none"}); err != nil || len(p) != 1 || p["contents"] != "read" {
		t.Fatalf("narrowed: %v %v", p, err)
	}
	for _, bad := range []map[string]string{{"issues": "write"}, {"actions": "read"}, {"contents": "bogus"}, {"contents": "none"}} {
		if _, err := g.checkPerms(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func testKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "app.pem")
	os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	return key, p
}

func verifyJWT(t *testing.T, pub *rsa.PublicKey, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt %q", tok)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("jwt signature: %v", err)
	}
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	json.Unmarshal(b, &claims)
	return claims
}

// fakeGH is a fake GitHub API: it issues numbered tokens and records
// requests and revocations.
type fakeGH struct {
	t       *testing.T
	pub     *rsa.PublicKey
	mu      sync.Mutex
	lookups int
	bodies  []map[string]any
	n       atomic.Int32
	revoked []string
}

func newFakeGH(t *testing.T, pub *rsa.PublicKey) (*fakeGH, string) {
	f := &fakeGH{t: t, pub: pub}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeGH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == "GET" && r.URL.Path == "/repos/thomwiggers/a/installation":
		verifyJWT(f.t, f.pub, auth)
		f.lookups++
		w.Write([]byte(`{"id": 42}`))
	case r.Method == "POST" && r.URL.Path == "/app/installations/42/access_tokens":
		verifyJWT(f.t, f.pub, auth)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.bodies = append(f.bodies, body)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token": "ghs_tok%d", "expires_at": %q}`, f.n.Add(1), time.Now().Add(time.Hour).Format(time.RFC3339))
	case r.Method == "DELETE" && r.URL.Path == "/installation/token" && strings.HasPrefix(auth, "ghs_"):
		f.revoked = append(f.revoked, auth)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (f *fakeGH) revokedTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(slices.Values(f.revoked))
}

func TestMint(t *testing.T) {
	key, keyPath := testKey(t)
	g := newGHApp(&GitHubConfig{AppID: "123", PrivateKeyFile: keyPath, Permissions: map[string]string{"contents": "write"}})
	f, url := newFakeGH(t, &key.PublicKey)
	g.base = url

	for range 2 {
		tok, err := g.mint(t.Context(), "thomwiggers", []string{"a", "b"}, map[string]string{"contents": "read"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(tok.Token, "ghs_tok") || tok.ExpiresAt.Before(time.Now()) {
			t.Fatalf("token %+v", tok)
		}
	}
	if f.lookups != 1 {
		t.Errorf("installation looked up %d times, want 1 (cached)", f.lookups)
	}
	got, _ := json.Marshal(f.bodies[0])
	if string(got) != `{"permissions":{"contents":"read"},"repositories":["a","b"]}` {
		t.Errorf("token request %s", got)
	}
	if err := g.revoke(t.Context(), "ghs_tok1"); err != nil {
		t.Error(err)
	}

	claims := verifyJWT(t, &key.PublicKey, must(signJWT(key, "123", time.Unix(1_000_000, 0))))
	if claims["iss"] != "123" || claims["iat"].(float64) != 1_000_000-60 || claims["exp"].(float64) != 1_000_000+540 {
		t.Errorf("claims %v", claims)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestTokenStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	s := must(openTokenStore(path))
	exp := time.Now().Add(time.Hour)
	for i := range 4 {
		revoke, ok, err := s.add("h/a", issuedToken{fmt.Sprintf("t%d", i), exp.Add(time.Duration(i) * time.Minute)})
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		if want := max(0, i+1-keepTokens); len(revoke) != min(1, want) || (len(revoke) == 1 && revoke[0] != fmt.Sprintf("t%d", i-keepTokens)) {
			t.Fatalf("add %d: revoke %v", i, revoke)
		}
	}
	s.add("h/old", issuedToken{"expired", time.Now().Add(-time.Minute)})

	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("store file: %v %v", fi, err)
	}
	s = must(openTokenStore(path)) // survives a restart
	if s.count("h/a") != 2 || s.count("h/old") != 0 {
		t.Fatalf("counts %d %d", s.count("h/a"), s.count("h/old"))
	}
	revoke := must(s.block("h/a"))
	slices.Sort(revoke)
	if !slices.Equal(revoke, []string{"t2", "t3"}) || s.count("h/a") != 0 {
		t.Fatalf("block: %v", revoke)
	}
	if revoke, ok, _ := s.add("h/a", issuedToken{"late", exp}); ok || !slices.Equal(revoke, []string{"late"}) {
		t.Fatalf("add while blocked: %v %v", revoke, ok)
	}
	s.unblock("h/a")
	if _, ok, _ := s.add("h/a", issuedToken{"new", exp}); !ok {
		t.Fatal("blocked after unblock")
	}
}

// fakeTS is a fake Tailscale API for the OAuth token and device calls.
type fakeTS struct {
	mu      sync.Mutex
	devices map[string]tsDevice // nodeId
	deleted []string
}

func newFakeTS(t *testing.T, devices ...tsDevice) *fakeTS {
	f := &fakeTS{devices: map[string]tsDevice{}}
	for _, d := range devices {
		f.devices[d.NodeID] = d
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := tsAPI
	tsAPI = srv.URL
	t.Cleanup(func() { tsAPI = old })
	return f
}

func (f *fakeTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/oauth/token" {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"tsat","token_type":"bearer","expires_in":3600}`))
		return
	}
	if r.Header.Get("Authorization") != "Bearer tsat" {
		http.Error(w, "unauthorized", 401)
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/device/"); ok {
		d, ok := f.devices[id]
		if !ok {
			http.Error(w, "not found", 404)
			return
		}
		if r.Method == "DELETE" {
			delete(f.devices, id)
			f.deleted = append(f.deleted, id)
			return
		}
		json.NewEncoder(w).Encode(d)
		return
	}
	if r.URL.Path == "/tailnet/-/devices" {
		var l []tsDevice
		for _, d := range f.devices {
			l = append(l, d)
		}
		json.NewEncoder(w).Encode(map[string]any{"devices": l})
		return
	}
	http.Error(w, "not found", 404)
}

// endpointService sets up a service whose one container, local/box, lives
// in a map instead of Incus.
func endpointService(t *testing.T) (*service, *fakeGH, map[string]string, string) {
	key, keyPath := testKey(t)
	s := testService(t, fakeWhoIs{
		"100.64.0.10": who("tagged-devices", "nBOX", "tag:devbox"),
		"100.64.0.11": who("tagged-devices", "nOTHER", "tag:devbox"),
		"100.64.0.12": who("tagged-devices", "nX", "tag:other"),
		"100.64.0.1":  who("thomwiggers@github", "nLAPTOP"),
	})
	s.cfg.GitHub.PrivateKeyFile = keyPath
	s.cfg.Tailscale.OAuthClientSecretFile = writeTemp(t, "tskey-client-x")
	f, url := newFakeGH(t, &key.PublicKey)
	s.gh.base = url
	s.allowHost("devboxd")
	secret, hash := newContainerSecret("local", "box")
	var mu sync.Mutex
	config := map[string]string{keyManaged: "true", keySecretHash: hash, keyGitHubRepos: "thomwiggers/a", keyGitHubPerms: `{"contents":"read"}`}
	s.containerConfig = func(h *host, name string) (map[string]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if h.cfg.Name != "local" || name != "box" || config == nil {
			return nil, fmt.Errorf("%s/%s: not found", h.cfg.Name, name)
		}
		return maps(config), nil
	}
	s.setContainerConfig = func(_ context.Context, h *host, name string, set map[string]string, check func(map[string]string) error) error {
		mu.Lock()
		defer mu.Unlock()
		if check != nil {
			if err := check(config); err != nil {
				return err
			}
		}
		for k, v := range set {
			if v == "" {
				delete(config, k)
			} else {
				config[k] = v
			}
		}
		return nil
	}
	s.deleteInstance = func(context.Context, *host, string) error {
		mu.Lock()
		defer mu.Unlock()
		clear(config)
		config = nil
		return nil
	}
	return s, f, config, secret
}

func maps(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func call(t *testing.T, h http.Handler, path, remote, secret string) (int, string) {
	t.Helper()
	r := httptest.NewRequest("POST", "http://devboxd"+path, nil)
	r.RemoteAddr = remote
	if secret != "" {
		r.Header.Set("Authorization", "Bearer "+secret)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestContainerEndpoints(t *testing.T) {
	s, f, config, secret := endpointService(t)
	h := s.routes()
	other, _ := newContainerSecret("local", "box")
	const box, otherBox = "100.64.0.10:5555", "100.64.0.11:5555"

	// Before registration nobody gets a token.
	if code, _ := call(t, h, "/v1/github-token", box, secret); code != 403 {
		t.Fatalf("token before register: %d", code)
	}
	for name, tc := range map[string]struct{ remote, secret string }{
		"node without the tag": {"100.64.0.12:1", secret},
		"user node":            {"100.64.0.1:1", secret},
		"wrong secret":         {box, other},
		"no secret":            {box, ""},
		"unknown container":    {box, "local.nope.AAAA"},
	} {
		if code, _ := call(t, h, "/v1/register", tc.remote, tc.secret); code != 403 {
			t.Errorf("register, %s: %d", name, code)
		}
	}
	if code, _ := call(t, h, "/v1/register", box, secret); code != 204 || config[keyTailscaleNode] != "nBOX" {
		t.Fatalf("register: %d, node %q", code, config[keyTailscaleNode])
	}
	if code, _ := call(t, h, "/v1/register", box, secret); code != 204 {
		t.Fatalf("re-register: %d", code)
	}
	if code, _ := call(t, h, "/v1/register", otherBox, secret); code != 403 || config[keyTailscaleNode] != "nBOX" {
		t.Fatalf("register from another node: %d, node %q", code, config[keyTailscaleNode])
	}

	if code, body := call(t, h, "/v1/github-token", otherBox, secret); code != 403 {
		t.Fatalf("token for a copied secret: %d %s", code, body)
	}
	var issued []string
	for range 3 {
		code, body := call(t, h, "/v1/github-token", box, secret)
		if code != 200 || !strings.HasPrefix(body, "ghs_tok") {
			t.Fatalf("token: %d %q", code, body)
		}
		issued = append(issued, strings.TrimSpace(body))
	}
	if got, _ := json.Marshal(f.bodies[len(f.bodies)-1]); string(got) != `{"permissions":{"contents":"read"},"repositories":["a"]}` {
		t.Errorf("token request %s", got)
	}
	// The oldest beyond keepTokens is revoked in the background.
	waitFor(t, func() bool { return slices.Contains(f.revokedTokens(), issued[0]) })
	if n := s.tokens.count("local/box"); n != keepTokens {
		t.Fatalf("%d live tokens recorded", n)
	}

	// Tightened configuration applies to existing containers.
	s.cfg.GitHub.AllowedOwners = []string{"someone-else"}
	if code, _ := call(t, h, "/v1/github-token", box, secret); code != 403 {
		t.Errorf("token for a no longer allowed owner: %d", code)
	}
	s.cfg.GitHub.AllowedOwners = nil

	// Removing access revokes what was issued; the container is told 204.
	if err := s.setGitHub(t.Context(), s.byName["local"], "box", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := call(t, h, "/v1/github-token", box, secret); code != 204 || body != "" {
		t.Fatalf("token without access: %d %q", code, body)
	}
	for _, tok := range issued {
		if !slices.Contains(f.revokedTokens(), tok) {
			t.Errorf("%s not revoked after removing access", tok)
		}
	}
	if s.tokens.count("local/box") != 0 {
		t.Error("tokens still recorded")
	}
}

func TestDelete(t *testing.T) {
	s, f, config, secret := endpointService(t)
	ts := newFakeTS(t,
		tsDevice{ID: "1", NodeID: "nBOX", Hostname: "box", Tags: []string{"tag:devbox"}},
		tsDevice{ID: "2", NodeID: "nLAPTOP", Hostname: "box", Tags: nil},
	)
	h := s.routes()
	call(t, h, "/v1/register", "100.64.0.10:1", secret)
	_, tok := call(t, h, "/v1/github-token", "100.64.0.10:1", secret)
	_ = config

	if err := s.delete(t.Context(), s.byName["local"], "box"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.revokedTokens(), strings.TrimSpace(tok)) {
		t.Error("GitHub token not revoked")
	}
	if !slices.Equal(ts.deleted, []string{"nBOX"}) {
		t.Errorf("tailnet devices deleted: %v (want only the registered node)", ts.deleted)
	}
	// Deleting again (already gone) still succeeds, by hostname, and never
	// touches the untagged device of the same name.
	if err := s.delete(t.Context(), s.byName["local"], "box"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ts.deleted, []string{"nBOX"}) {
		t.Errorf("tailnet devices deleted: %v", ts.deleted)
	}
	if code, _ := call(t, h, "/v1/github-token", "100.64.0.10:1", secret); code != 403 {
		t.Errorf("token after delete: %d", code)
	}
}

func TestDeleteNodeRefusesUntagged(t *testing.T) {
	newFakeTS(t, tsDevice{ID: "2", NodeID: "nLAPTOP", Hostname: "laptop"})
	tc := &tsClient{cfg: &TailscaleConfig{OAuthClientID: "x", OAuthClientSecretFile: writeTemp(t, "secret"), Tags: []string{"tag:devbox"}}}
	if err := tc.deleteNode(t.Context(), "nLAPTOP"); err == nil {
		t.Fatal("deleted an untagged device")
	}
	if err := tc.deleteNode(t.Context(), "nGONE"); err != nil {
		t.Fatalf("missing device: %v", err)
	}
}

func writeTemp(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "f")
	os.WriteFile(p, []byte(s), 0o600)
	return p
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 200 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}
