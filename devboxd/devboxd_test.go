package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := loadConfig("example.config.json")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestExampleConfig(t *testing.T) {
	cfg := testConfig(t)
	if len(cfg.Hosts) != 2 || cfg.Image.Alias != "ubuntu/24.04/cloud" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestConfigRejects(t *testing.T) {
	for name, body := range map[string]string{
		"unknown field": `{"allowed_users":["a@b"],"bogus":1}`,
		"no users":      `{"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["tag:a"]},"hosts":[{"name":"a","url":"unix:///x","profile":"p"}]}`,
		"bad tag":       `{"allowed_users":["a@b"],"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["devbox"]},"hosts":[{"name":"a","url":"unix:///x","profile":"p"}]}`,
		"https no cert": `{"allowed_users":["a@b"],"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["tag:a"]},"hosts":[{"name":"a","url":"https://x:8443","profile":"p"}]}`,
		"dup host":      `{"allowed_users":["a@b"],"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["tag:a"]},"hosts":[{"name":"a","url":"unix:///x","profile":"p"},{"name":"a","url":"unix:///x","profile":"p"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.json")
			os.WriteFile(p, []byte(body), 0o600)
			if _, err := loadConfig(p); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestUserData(t *testing.T) {
	cfg := testConfig(t)
	cfg.BootstrapURL = "https://example.com/it's.sh"
	ud, err := userData(cfg, "https://devboxd.example.ts.net")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ud, "#cloud-config\n") {
		t.Fatal("missing #cloud-config header")
	}
	var doc struct {
		Users      []map[string]any `yaml:"users"`
		WriteFiles []struct {
			Path, Content string
		} `yaml:"write_files"`
		Runcmd [][]string `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(ud), &doc); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range doc.WriteFiles {
		files[f.Path] = f.Content
	}
	if doc.Users[0]["name"] != "thom" || doc.Runcmd[0][0] != "/usr/local/sbin/devbox-provision" {
		t.Fatalf("unexpected user-data:\n%s", ud)
	}
	if got := files["/etc/devbox.env"]; got != "DEVBOX_USER=thom\nDEVBOXD_URL=https://devboxd.example.ts.net\n" {
		t.Errorf("devbox.env: %q", got)
	}
	script := files["/usr/local/sbin/devbox-provision"]
	for _, want := range []string{
		`'https://example.com/it'\''s.sh'`,
		`--hostname="$(hostname -s)" '--ssh'`,
		"THOM_NO_SECRETS=1",
		"status ready",
		"systemctl start devbox-gh-token.service",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(ud, "tskey-") {
		t.Error("user-data contains an auth key")
	}

	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	for _, name := range []string{"/usr/local/sbin/devbox-provision", "/usr/local/sbin/devbox-gh-token"} {
		p := filepath.Join(t.TempDir(), filepath.Base(name))
		os.WriteFile(p, []byte(files[name]), 0o755)
		if out, err := exec.Command(sc, p).CombinedOutput(); err != nil {
			t.Errorf("shellcheck %s:\n%s", name, out)
		}
	}
}

type fakeWhoIs map[string]*apitype.WhoIsResponse

func (f fakeWhoIs) WhoIs(_ context.Context, addr string) (*apitype.WhoIsResponse, error) {
	host, _, _ := strings.Cut(addr, ":")
	if r, ok := f[host]; ok {
		return r, nil
	}
	return nil, errors.New("not found")
}

func who(login string, tags ...string) *apitype.WhoIsResponse {
	return &apitype.WhoIsResponse{
		Node:        &tailcfg.Node{Name: "n.", Tags: tags},
		UserProfile: &tailcfg.UserProfile{LoginName: login},
	}
}

func TestAuth(t *testing.T) {
	cfg := testConfig(t)
	s := newService(cfg, fakeWhoIs{
		"100.64.0.1": who("thomwiggers@github"),
		"100.64.0.2": who("mallory@github"),
		"100.64.0.3": who("tagged-devices", "tag:devbox"),
	})
	s.allowHost("devboxd", "devboxd.example.ts.net", "100.100.1.1")

	for _, tc := range []struct {
		name, method, host, remote string
		hdr                        map[string]string
		want                       int
	}{
		{"owner", "GET", "devboxd", "100.64.0.1:1234", nil, 200},
		{"owner fqdn", "GET", "devboxd.example.ts.net", "100.64.0.1:1234", nil, 200},
		{"owner ip", "GET", "100.100.1.1:80", "100.64.0.1:1234", nil, 200},
		{"other user", "GET", "devboxd", "100.64.0.2:1234", nil, 403},
		{"tagged node", "GET", "devboxd", "100.64.0.3:1234", nil, 403},
		{"unknown peer", "GET", "devboxd", "100.64.0.9:1234", nil, 403},
		{"rebinding", "GET", "evil.example", "100.64.0.1:1234", nil, 421},
		{"cross-site post", "POST", "devboxd", "100.64.0.1:1234",
			map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, 403},
		{"same-origin post", "POST", "devboxd", "100.64.0.1:1234",
			map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "http://devboxd"}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://"+tc.host+"/x", nil)
			r.RemoteAddr = tc.remote
			for k, v := range tc.hdr {
				r.Header.Set(k, v)
			}
			var got string
			h := s.hostCheck(s.auth(http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = login(r)
			}))))
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("status %d, want %d", w.Code, tc.want)
			}
			if tc.want == 200 && got != "thomwiggers@github" {
				t.Fatalf("login %q", got)
			}
		})
	}
}

func TestStartValidates(t *testing.T) {
	s := newService(testConfig(t), fakeWhoIs{})
	for _, tc := range [][2]string{{"nope", "box"}, {"local", "Box"}, {"local", "-x"}, {"local", "a_b"}, {"local", ""}} {
		if err := s.startCreate("u", tc[0], tc[1], ""); err == nil {
			t.Errorf("startCreate(%q, %q) accepted", tc[0], tc[1])
		}
		if err := s.startDelete("u", tc[0], tc[1], ""); err == nil {
			t.Errorf("startDelete(%q, %q) accepted", tc[0], tc[1])
		}
	}
	for _, repos := range []string{"thomwiggers", "other/x", "thomwiggers/a, other/b", "thomwiggers/../x"} {
		if err := s.startCreate("u", "local", "box", repos); err == nil {
			t.Errorf("startCreate with repos %q accepted", repos)
		}
	}
}
