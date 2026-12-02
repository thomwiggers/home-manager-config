package main

import (
	"bytes"
	_ "embed"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

//go:embed provision.sh.tmpl
var provisionTmpl string

var provision = template.Must(template.New("provision").Funcs(template.FuncMap{"q": shellQuote}).Parse(provisionTmpl))

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// userData renders the #cloud-config for a new container. It holds no
// secrets: those are pushed as files (see createInstance).
func userData(cfg *Config) (string, error) {
	upFlags := append([]string{}, cfg.Tailscale.UpFlags...)
	if cfg.Tailscale.SSH {
		upFlags = append(upFlags, "--ssh")
	}
	var script bytes.Buffer
	if err := provision.Execute(&script, map[string]any{
		"User":         cfg.User,
		"BootstrapURL": cfg.BootstrapURL,
		"UpFlags":      upFlags,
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
		"write_files": []any{map[string]any{
			"path":        "/usr/local/sbin/devbox-provision",
			"permissions": "0755",
			"content":     script.String(),
		}},
		"runcmd": []any{[]string{"/usr/local/sbin/devbox-provision"}},
	}
	b, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return "#cloud-config\n" + string(b), nil
}
