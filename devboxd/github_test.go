package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// fakeGitHub serves the two endpoints mint uses.
func fakeGitHub(t *testing.T, pub *rsa.PublicKey) (*httptest.Server, *atomic.Int32, *[]map[string]any) {
	var lookups atomic.Int32
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/thomwiggers/a/installation":
			verifyJWT(t, pub, auth)
			lookups.Add(1)
			w.Write([]byte(`{"id": 42}`))
		case r.Method == "POST" && r.URL.Path == "/app/installations/42/access_tokens":
			verifyJWT(t, pub, auth)
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			bodies = append(bodies, body)
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"token": "ghs_abc123", "expires_at": "2030-01-01T00:00:00Z"}`))
		case r.Method == "DELETE" && r.URL.Path == "/installation/token" && auth == "ghs_abc123":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &lookups, &bodies
}

func TestMint(t *testing.T) {
	key, keyPath := testKey(t)
	cfg := &GitHubConfig{AppID: "123", PrivateKeyFile: keyPath, Permissions: map[string]string{"contents": "write"}}
	g := newGHApp(cfg)
	srv, lookups, bodies := fakeGitHub(t, &key.PublicKey)
	g.base = srv.URL

	for range 2 {
		tok, err := g.mint(t.Context(), "thomwiggers", []string{"a", "b"})
		if err != nil {
			t.Fatal(err)
		}
		if tok.Token != "ghs_abc123" || tok.ExpiresAt.Year() != 2030 {
			t.Fatalf("token %+v", tok)
		}
	}
	if n := lookups.Load(); n != 1 {
		t.Errorf("installation looked up %d times, want 1 (cached)", n)
	}
	got, _ := json.Marshal((*bodies)[0])
	if string(got) != `{"permissions":{"contents":"write"},"repositories":["a","b"]}` {
		t.Errorf("token request %s", got)
	}
	if err := g.revoke(t.Context(), "ghs_abc123"); err != nil {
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

func TestGitHubTokenEndpoint(t *testing.T) {
	key, keyPath := testKey(t)
	cfg := testConfig(t)
	cfg.GitHub.PrivateKeyFile = keyPath
	s := newService(cfg, fakeWhoIs{
		"100.64.0.10": who("tagged-devices", "tag:devbox"),
		"100.64.0.11": who("tagged-devices", "tag:devbox"),
		"100.64.0.12": who("tagged-devices", "tag:other"),
		"100.64.0.1":  who("thomwiggers@github"),
	})
	srv, _, _ := fakeGitHub(t, &key.PublicKey)
	s.gh.base = srv.URL
	s.allowHost("devboxd")

	secret, hash := newContainerSecret("local", "box")
	repos := "thomwiggers/a"
	s.identity = func(h *host, name string) (map[string]string, []netip.Addr, error) {
		if h.cfg.Name != "local" || name != "box" {
			t.Fatalf("identity(%s, %s)", h.cfg.Name, name)
		}
		return map[string]string{keyManaged: "true", keySecretHash: hash, keyGitHubRepos: repos},
			[]netip.Addr{netip.MustParseAddr("100.64.0.10")}, nil
	}
	other, _ := newContainerSecret("local", "box")
	h := s.routes()

	for _, tc := range []struct {
		name, remote, secret, repos string
		want                        int
	}{
		{"container", "100.64.0.10:5555", secret, repos, 200},
		{"other tagged node with the secret", "100.64.0.11:5555", secret, repos, 403},
		{"node without the tag", "100.64.0.12:5555", secret, repos, 403},
		{"user node", "100.64.0.1:5555", secret, repos, 403},
		{"wrong secret", "100.64.0.10:5555", other, repos, 403},
		{"no secret", "100.64.0.10:5555", "", repos, 403},
		{"owner no longer allowed", "100.64.0.10:5555", secret, "x/a", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos = tc.repos
			r := httptest.NewRequest("POST", "http://devboxd/v1/github-token", nil)
			r.RemoteAddr = tc.remote
			if tc.secret != "" {
				r.Header.Set("Authorization", "Bearer "+tc.secret)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.want, w.Body)
			}
			if tc.want == 200 && w.Body.String() != "ghs_abc123\n" {
				t.Fatalf("body %q", w.Body)
			}
		})
	}
}
