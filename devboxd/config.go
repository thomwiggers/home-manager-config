package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Config is the JSON configuration file. Secrets are never inline: every
// secret is a path, read when it is needed, so rotating one needs no restart.
type Config struct {
	// Hostname of the service on the tailnet.
	Hostname string `json:"hostname"`
	// tsnet state (node key etc.).
	StateDir string `json:"state_dir"`
	// Serve HTTPS on :443 with a Tailscale certificate (needs HTTPS enabled
	// in the tailnet); plain HTTP on :80 then redirects. Otherwise only HTTP
	// on :80, which WireGuard already encrypts.
	HTTPS bool `json:"https"`
	// Tailscale login names (as WhoIs reports them, e.g. "alice@github")
	// that may use the service. Tagged nodes are always refused.
	AllowedUsers []string `json:"allowed_users"`

	Tailscale TailscaleConfig `json:"tailscale"`
	// Optional: a GitHub App whose installation tokens the containers get.
	GitHub GitHubConfig `json:"github"`
	// Optional: a `claude setup-token` token.
	Claude SecretConfig `json:"claude"`

	// Account created in the containers; bootstrap.sh needs one that is in
	// `users` in flake.nix.
	User string `json:"user"`
	// Fetched by cloud-init and piped into sh (THOM_NO_SECRETS=1).
	BootstrapURL      string   `json:"bootstrap_url"`
	SSHAuthorizedKeys []string `json:"ssh_authorized_keys"`

	// Default image; hosts may override it.
	Image ImageConfig  `json:"image"`
	Hosts []HostConfig `json:"hosts"`
}

type TailscaleConfig struct {
	// OAuth client with the auth_keys (write) scope, and devices:core
	// (write) if DeleteDevices is set, owning Tags.
	OAuthClientID         string `json:"oauth_client_id"`
	OAuthClientSecretFile string `json:"oauth_client_secret_file"`
	// Tags of the containers' auth keys (required for OAuth-created keys).
	Tags []string `json:"tags"`
	// Tags of devboxd's own node, when it joins with the OAuth client
	// (no state yet and TS_AUTHKEY unset).
	ServiceTags []string `json:"service_tags"`
	// Pass --ssh to `tailscale up` in the containers.
	SSH bool `json:"ssh"`
	// Remove the container's device from the tailnet when it is deleted.
	DeleteDevices bool `json:"delete_devices"`
	// Extra arguments for `tailscale up`, e.g. ["--accept-dns=false"].
	UpFlags []string `json:"up_flags"`
}

type GitHubConfig struct {
	// App ID or client ID; empty disables GitHub.
	AppID          string `json:"app_id"`
	PrivateKeyFile string `json:"private_key_file"`
	// Permissions of every container's token, e.g. {"contents": "write"};
	// at most what the app was granted. metadata:read is implied.
	Permissions map[string]string `json:"permissions"`
	// If set, containers can only be given repositories of these owners.
	AllowedOwners []string `json:"allowed_owners"`
}

type SecretConfig struct {
	TokenFile string `json:"token_file"`
}

type ImageConfig struct {
	Server   string `json:"server"`
	Protocol string `json:"protocol"`
	// Must be a cloud variant (with cloud-init), e.g. ubuntu/24.04/cloud.
	Alias string `json:"alias"`
}

type HostConfig struct {
	Name string `json:"name"`
	// https://host:8443, or unix:///var/lib/incus/unix.socket.
	URL string `json:"url"`
	// PEM files; the client certificate must be trusted by the host.
	ClientCert string `json:"client_cert"`
	ClientKey  string `json:"client_key"`
	// The host's certificate; empty to verify against the system CAs.
	ServerCert string `json:"server_cert"`
	Project    string `json:"project"`
	// Profile the containers are created with (network, storage, limits,
	// /dev/net/tun for tailscaled).
	Profile string       `json:"profile"`
	Image   *ImageConfig `json:"image"`
}

var (
	nameRE = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	tagRE  = regexp.MustCompile(`^tag:[a-zA-Z0-9-]+$`)
)

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := &Config{
		Hostname:     "devboxd",
		StateDir:     "/var/lib/devboxd/tsnet",
		User:         "thom",
		BootstrapURL: "https://raw.githubusercontent.com/thomwiggers/home-manager-config/main/bootstrap.sh",
		Image: ImageConfig{
			Server:   "https://images.linuxcontainers.org",
			Protocol: "simplestreams",
			Alias:    "ubuntu/24.04/cloud",
		},
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, cfg.validate()
}

func (c *Config) validate() error {
	var errs []error
	if len(c.AllowedUsers) == 0 {
		errs = append(errs, errors.New("allowed_users is empty"))
	}
	if c.Tailscale.OAuthClientID == "" || c.Tailscale.OAuthClientSecretFile == "" {
		errs = append(errs, errors.New("tailscale.oauth_client_id and oauth_client_secret_file are required"))
	}
	if len(c.Tailscale.Tags) == 0 {
		errs = append(errs, errors.New("tailscale.tags is required (OAuth auth keys must be tagged)"))
	}
	for _, t := range append(append([]string{}, c.Tailscale.Tags...), c.Tailscale.ServiceTags...) {
		if !tagRE.MatchString(t) {
			errs = append(errs, fmt.Errorf("invalid tag %q", t))
		}
	}
	if g := c.GitHub; g.AppID != "" {
		if g.PrivateKeyFile == "" || len(g.Permissions) == 0 {
			errs = append(errs, errors.New("github: private_key_file and permissions are required with app_id"))
		}
		for k, v := range g.Permissions {
			if v != "read" && v != "write" && v != "admin" {
				errs = append(errs, fmt.Errorf("github.permissions.%s: %q is not read, write or admin", k, v))
			}
		}
	}
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`).MatchString(c.User) {
		errs = append(errs, fmt.Errorf("invalid user %q", c.User))
	}
	if len(c.Hosts) == 0 {
		errs = append(errs, errors.New("no hosts"))
	}
	seen := map[string]bool{}
	for i, h := range c.Hosts {
		switch {
		case !nameRE.MatchString(h.Name):
			errs = append(errs, fmt.Errorf("hosts[%d]: invalid name %q", i, h.Name))
		case seen[h.Name]:
			errs = append(errs, fmt.Errorf("hosts[%d]: duplicate name %q", i, h.Name))
		}
		seen[h.Name] = true
		if h.URL == "" || h.Profile == "" {
			errs = append(errs, fmt.Errorf("hosts[%d]: url and profile are required", i))
		}
		if strings.HasPrefix(h.URL, "https://") && (h.ClientCert == "" || h.ClientKey == "") {
			errs = append(errs, fmt.Errorf("hosts[%d]: client_cert and client_key are required for https", i))
		}
	}
	return errors.Join(errs...)
}

func (c *Config) allowed(login string) bool {
	for _, u := range c.AllowedUsers {
		if strings.EqualFold(u, login) {
			return true
		}
	}
	return false
}

// readSecret returns the trimmed contents of path, or "" if path is "".
func readSecret(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}
