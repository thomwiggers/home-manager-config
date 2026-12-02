package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTemplates renders both pages with sample data. With
// DEVBOXD_RENDER_DIR set, it also writes them there to look at.
func TestTemplates(t *testing.T) {
	s := testService(t, fakeWhoIs{})
	r := httptest.NewRequest("GET", "/", nil)
	in := Instance{
		Host: "nuc", Name: "scratch", Status: "Running", Provision: "home-manager",
		Tailscale: []string{"100.101.102.103", "fd7a:115c:a1e0::1"}, CreatedBy: "thomwiggers@github",
		Image: "Ubuntu 24.04", Profiles: []string{"devbox"}, CPU: "4", Memory: "8GiB",
		Repos: "thomwiggers/a,thomwiggers/b", Permissions: map[string]string{"contents": "write", "issues": "read"},
		Node: "nAbCdEf1CNTRL", Tokens: 2,
	}
	stopped := Instance{Host: "local", Name: "old", Status: "Stopped", Image: "Debian 13", Profiles: []string{"devbox-large"}}
	jobs := []job{{Host: "local", Name: "new", Action: "creating", State: "running", Started: time.Now()}}

	pages := map[string]map[string]any{}
	d := s.common(r)
	d["Listing"] = listing{Instances: []Instance{in, stopped}, Jobs: jobs, Errors: []hostError{{"nuc2", "connection refused"}}}
	d["Hosts"], d["Images"], d["SSH"], d["Perms"] = s.cfg.Hosts, s.cfg.Images, true, s.permChoices(nil)
	pages["index"] = d
	d = s.common(r)
	d["HostName"], d["Name"], d["I"], d["Perms"] = in.Host, in.Name, &in, s.permChoices(in.Permissions)
	d["Log"] = "Cloud-init v. 24.4 running 'modules:final'\n==> Activating thom@linux\n"
	pages["instance"] = d
	d = s.common(r)
	d["HostName"], d["Name"], d["I"], d["Perms"] = stopped.Host, stopped.Name, &stopped, s.permChoices(nil)
	pages["instance-stopped"] = d

	want := map[string][]string{
		"index":            {"New container", `value="local/devbox-large"`, "Debian 13", `name="perm_workflows"`, "/c/nuc/scratch", "nuc2: connection refused", "creating"},
		"instance":         {"nAbCdEf1CNTRL", "/c/nuc/scratch/restart", "/c/nuc/scratch/delete", `value="thomwiggers/a,thomwiggers/b"`, "<option selected>read</option>", "2 live token(s)", "Activating thom@linux"},
		"instance-stopped": {"/c/local/old/start", "not registered yet"},
	}
	for name, data := range pages {
		var b strings.Builder
		tmplName := strings.TrimSuffix(name, "-stopped")
		if err := tmpl.ExecuteTemplate(&b, tmplName, data); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range want[name] {
			if !strings.Contains(b.String(), w) {
				t.Errorf("%s lacks %q", name, w)
			}
		}
		if dir := os.Getenv("DEVBOXD_RENDER_DIR"); dir != "" {
			os.WriteFile(filepath.Join(dir, name+".html"), []byte(b.String()), 0o644)
		}
	}
}
