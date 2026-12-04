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
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := loadConfig("example.config.json")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func testService(t *testing.T, who fakeWhoIs) *service {
	t.Helper()
	tokens, err := openTokenStore(filepath.Join(t.TempDir(), "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	return newService(testConfig(t), who, tokens)
}

func TestExampleConfig(t *testing.T) {
	cfg := testConfig(t)
	if len(cfg.Hosts) != 2 || len(cfg.Images) != 2 || cfg.Images[1].Server != "https://images.linuxcontainers.org" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestConfigRejects(t *testing.T) {
	ts := `"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["tag:a"]}`
	host := `{"name":"a","url":"unix:///x","profiles":["p"]}`
	for name, body := range map[string]string{
		"unknown field": `{"allowed_users":["a@b"],"bogus":1}`,
		"no users":      `{` + ts + `,"hosts":[` + host + `]}`,
		"bad tag":       `{"allowed_users":["a@b"],"tailscale":{"oauth_client_id":"x","oauth_client_secret_file":"/x","tags":["devbox"]},"hosts":[` + host + `]}`,
		"https no cert": `{"allowed_users":["a@b"],` + ts + `,"hosts":[{"name":"a","url":"https://x:8443","profiles":["p"]}]}`,
		"no profiles":   `{"allowed_users":["a@b"],` + ts + `,"hosts":[{"name":"a","url":"unix:///x"}]}`,
		"dup host":      `{"allowed_users":["a@b"],` + ts + `,"hosts":[` + host + `,` + host + `]}`,
		"bad perm":      `{"allowed_users":["a@b"],` + ts + `,"github":{"app_id":"1","private_key_file":"/k","permissions":{"contents":"all"}},"hosts":[` + host + `]}`,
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

func renderUserData(t *testing.T, cfg *Config, opts userDataOpts) (string, map[string]string) {
	t.Helper()
	ud, err := userData(cfg, "https://devboxd.example.ts.net", opts)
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
	if doc.Users[0]["name"] != "thom" || doc.Runcmd[0][0] != "/usr/local/sbin/devbox-provision" {
		t.Fatalf("unexpected user-data:\n%s", ud)
	}
	files := map[string]string{}
	for _, f := range doc.WriteFiles {
		files[f.Path] = f.Content
	}
	return ud, files
}

func TestUserData(t *testing.T) {
	cfg := testConfig(t)
	cfg.BootstrapURL = "https://example.com/it's.sh"
	ud, files := renderUserData(t, cfg, userDataOpts{SSH: true, GitHub: true})
	if got := files["/etc/devbox.env"]; got != "DEVBOX_USER=thom\nDEVBOXD_URL=https://devboxd.example.ts.net\n" {
		t.Errorf("devbox.env: %q", got)
	}
	script := files["/usr/local/sbin/devbox-provision"]
	for _, want := range []string{
		`'https://example.com/it'\''s.sh'`,
		`--hostname="$(hostname -s)" '--ssh'`,
		"THOM_NO_SECRETS=1",
		`"$DEVBOXD_URL/v1/register"`,
		"systemctl start devbox-gh-token.service",
		"status ready",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(ud, "tskey-") {
		t.Error("user-data contains an auth key")
	}

	_, files2 := renderUserData(t, cfg, userDataOpts{})
	s2 := files2["/usr/local/sbin/devbox-provision"]
	if strings.Contains(s2, "--ssh") || strings.Contains(s2, "devbox-gh-token.service") {
		t.Error("SSH or GitHub timer without the options")
	}

	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	for i, script := range []string{script, s2, files["/usr/local/sbin/devbox-gh-token"]} {
		p := filepath.Join(t.TempDir(), "s.sh")
		os.WriteFile(p, []byte(script), 0o755)
		if out, err := exec.Command(sc, p).CombinedOutput(); err != nil {
			t.Errorf("shellcheck of script %d:\n%s", i, out)
		}
	}
}

type fakeWhoIs map[string]*whoIsResponse

func (f fakeWhoIs) WhoIs(_ context.Context, addr string) (*whoIsResponse, error) {
	host, _, _ := strings.Cut(addr, ":")
	if r, ok := f[host]; ok {
		return r, nil
	}
	return nil, errors.New("not found")
}

func who(login, node string, tags ...string) *whoIsResponse {
	w := &whoIsResponse{}
	w.Node.StableID, w.Node.Name, w.Node.Tags = node, node+".example.ts.net.", tags
	w.UserProfile.LoginName = login
	return w
}

func TestAuth(t *testing.T) {
	s := testService(t, fakeWhoIs{
		"100.64.0.1": who("thomwiggers@github", "nLAPTOP"),
		"100.64.0.2": who("mallory@github", "nMAL"),
		"100.64.0.3": who("tagged-devices", "nBOX", "tag:devbox"),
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

func TestValidateCreate(t *testing.T) {
	s := testService(t, fakeWhoIs{})
	no := false
	p, err := s.validateCreate(createReq{
		Host: "local", Name: "box", Profile: "devbox-large", Image: "Debian 13",
		CPU: "4", Memory: "8GiB", Disk: "40GiB", TailscaleSSH: &no,
		Repos: "thomwiggers/a, thomwiggers/b", Permissions: map[string]string{"contents": "read", "issues": "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.image.Alias != "debian/13/cloud" || p.ssh || !p.claude || p.owner != "thomwiggers" ||
		len(p.perms) != 1 || p.perms["contents"] != "read" || joinRepos(p.owner, p.repos) != "thomwiggers/a,thomwiggers/b" {
		t.Fatalf("plan %+v", p)
	}
	if p, err := s.validateCreate(createReq{Host: "nuc", Name: "box"}); err != nil || p.req.Profile != "devbox" || p.image.Name != "Ubuntu 26.04" || !p.ssh {
		t.Fatalf("defaults: %+v %v", p, err)
	}

	for name, req := range map[string]createReq{
		"unknown host":      {Host: "nope", Name: "box"},
		"bad name":          {Host: "local", Name: "Box"},
		"name dash":         {Host: "local", Name: "-x"},
		"other profile":     {Host: "nuc", Name: "box", Profile: "devbox-large"},
		"unknown image":     {Host: "local", Name: "box", Image: "Arch"},
		"bad cpu":           {Host: "local", Name: "box", CPU: "all"},
		"bad memory":        {Host: "local", Name: "box", Memory: "8G"},
		"bad disk":          {Host: "local", Name: "box", Disk: "-1GiB"},
		"repo without name": {Host: "local", Name: "box", Repos: "thomwiggers"},
		"foreign owner":     {Host: "local", Name: "box", Repos: "other/x"},
		"two owners":        {Host: "local", Name: "box", Repos: "thomwiggers/a, other/b"},
		"dotdot":            {Host: "local", Name: "box", Repos: "thomwiggers/.."},
		"perm above max":    {Host: "local", Name: "box", Repos: "thomwiggers/a", Permissions: map[string]string{"contents": "admin"}},
		"perm not offered":  {Host: "local", Name: "box", Repos: "thomwiggers/a", Permissions: map[string]string{"administration": "read"}},
		"all perms none":    {Host: "local", Name: "box", Repos: "thomwiggers/a", Permissions: map[string]string{"contents": "none"}},
	} {
		if _, err := s.validateCreate(req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
