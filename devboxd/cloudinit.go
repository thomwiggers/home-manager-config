package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

//go:embed provision.sh.tmpl
var provisionTmpl string

//go:embed gh-token.sh
var ghTokenScript string

const ghTokenService = `[Unit]
Description=Fetch a GitHub token from devboxd
Wants=network-online.target
After=network-online.target tailscaled.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/devbox-gh-token
`

const ghTokenTimer = `[Unit]
Description=Refresh the GitHub token from devboxd

[Timer]
OnBootSec=30s
OnUnitActiveSec=20min

[Install]
WantedBy=timers.target
`

var provision = template.Must(template.New("provision").Funcs(template.FuncMap{"q": shellQuote}).Parse(provisionTmpl))

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type userDataOpts struct {
	SSH    bool // tailscale up --ssh
	GitHub bool // devboxd issues GitHub tokens: run the refresh timer
}

// userData renders the #cloud-config for a new container. It holds no
// secrets: those are pushed as files (see host.create). selfURL is
// devboxd's URL on the tailnet, for registration and GitHub tokens.
func userData(cfg *Config, selfURL string, opts userDataOpts) (string, error) {
	upFlags := append([]string{}, cfg.Tailscale.UpFlags...)
	if opts.SSH {
		upFlags = append(upFlags, "--ssh")
	}
	var script bytes.Buffer
	if err := provision.Execute(&script, map[string]any{
		"User":         cfg.User,
		"BootstrapURL": cfg.BootstrapURL,
		"UpFlags":      upFlags,
		"GitHub":       opts.GitHub,
	}); err != nil {
		return "", err
	}

	user := map[string]any{
		"name":        cfg.User,
		"shell":       "/bin/bash", // bootstrap.sh switches it to Nix's zsh
		"sudo":        "ALL=(ALL) NOPASSWD:ALL",
		"lock_passwd": true,
	}
	if len(cfg.SSHAuthorizedKeys) > 0 {
		user["ssh_authorized_keys"] = cfg.SSHAuthorizedKeys
	}
	doc := map[string]any{
		"users":          []any{user},
		"package_update": true,
		"packages":       []string{"ca-certificates", "curl", "git", "sudo", "xz-utils"},
		"write_files": []any{
			file("/usr/local/sbin/devbox-provision", "0755", script.String()),
			file("/etc/devbox.env", "0644", fmt.Sprintf("DEVBOX_USER=%s\nDEVBOXD_URL=%s\n", cfg.User, selfURL)),
			file("/usr/local/sbin/devbox-gh-token", "0755", ghTokenScript),
			file("/etc/systemd/system/devbox-gh-token.service", "0644", ghTokenService),
			file("/etc/systemd/system/devbox-gh-token.timer", "0644", ghTokenTimer),
		},
		"runcmd": []any{[]string{"/usr/local/sbin/devbox-provision"}},
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return "#cloud-config\n" + string(b), nil
}

func file(path, perm, content string) map[string]any {
	return map[string]any{"path": path, "permissions": perm, "content": content}
}
