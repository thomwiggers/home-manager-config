package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"

	incus "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"
)

const (
	keyManaged   = "user.devboxd.managed"
	keyCreatedBy = "user.devboxd.created-by"
	// Repositories (owner/name, comma-separated) the container's GitHub
	// tokens cover, and the SHA-256 of its devboxd secret.
	keyGitHubRepos = "user.devboxd.github-repos"
	keySecretHash  = "user.devboxd.secret-sha256"
	statusPath     = "/var/lib/devbox/status"
)

type host struct {
	cfg HostConfig

	mu  sync.Mutex
	srv incus.InstanceServer
}

func (h *host) connect() (incus.InstanceServer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.srv != nil {
		return h.srv, nil
	}
	args := &incus.ConnectionArgs{UserAgent: "devboxd"}
	read := func(p string) (string, error) {
		if p == "" {
			return "", nil
		}
		b, err := os.ReadFile(p)
		return string(b), err
	}
	var err error
	if args.TLSClientCert, err = read(h.cfg.ClientCert); err != nil {
		return nil, err
	}
	if args.TLSClientKey, err = read(h.cfg.ClientKey); err != nil {
		return nil, err
	}
	if args.TLSServerCert, err = read(h.cfg.ServerCert); err != nil {
		return nil, err
	}
	var srv incus.InstanceServer
	if path, ok := strings.CutPrefix(h.cfg.URL, "unix://"); ok {
		srv, err = incus.ConnectIncusUnix(path, args)
	} else {
		srv, err = incus.ConnectIncus(h.cfg.URL, args)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", h.cfg.Name, err)
	}
	if h.cfg.Project != "" {
		srv = srv.UseProject(h.cfg.Project)
	}
	h.srv = srv
	return srv, nil
}

type Instance struct {
	Host      string   `json:"host"`
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	Provision string   `json:"provision,omitempty"`
	Tailscale []string `json:"tailscale_ips,omitempty"`
	CreatedBy string   `json:"created_by,omitempty"`
	Repos     string   `json:"github_repos,omitempty"`
}

func (h *host) list(ctx context.Context) ([]Instance, error) {
	srv, err := h.connect()
	if err != nil {
		return nil, err
	}
	all, err := srv.GetInstancesFull(api.InstanceTypeContainer)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", h.cfg.Name, err)
	}
	var out []Instance
	for _, in := range all {
		if in.Config[keyManaged] != "true" {
			continue
		}
		i := Instance{Host: h.cfg.Name, Name: in.Name, Status: in.Status, CreatedBy: in.Config[keyCreatedBy], Repos: in.Config[keyGitHubRepos]}
		if in.State != nil {
			for _, a := range tailscaleAddrs(in.State) {
				i.Tailscale = append(i.Tailscale, a.String())
			}
		}
		if in.StatusCode == api.Running {
			i.Provision = readStatus(srv, in.Name)
		}
		out = append(out, i)
	}
	return out, nil
}

func tailscaleAddrs(st *api.InstanceState) []netip.Addr {
	var out []netip.Addr
	for _, a := range st.Network["tailscale0"].Addresses {
		if ip, err := netip.ParseAddr(a.Address); err == nil && a.Scope == "global" {
			out = append(out, ip)
		}
	}
	return out
}

// identity returns a running devboxd container's config and the tailnet
// addresses Incus sees on it.
func (h *host) identity(name string) (map[string]string, []netip.Addr, error) {
	srv, err := h.connect()
	if err != nil {
		return nil, nil, err
	}
	in, _, err := srv.GetInstance(name)
	if err != nil {
		return nil, nil, err
	}
	if in.Config[keyManaged] != "true" {
		return nil, nil, fmt.Errorf("%s/%s was not created by devboxd", h.cfg.Name, name)
	}
	st, _, err := srv.GetInstanceState(name)
	if err != nil {
		return nil, nil, err
	}
	return in.Config, tailscaleAddrs(st), nil
}

func readStatus(srv incus.InstanceServer, name string) string {
	rc, _, err := srv.GetInstanceFile(name, statusPath)
	if err != nil {
		return "unknown"
	}
	defer rc.Close()
	b, _ := io.ReadAll(io.LimitReader(rc, 512))
	if s := strings.TrimSpace(string(b)); s != "" {
		return s
	}
	return "pending"
}

func (h *host) exists(name string) (bool, error) {
	srv, err := h.connect()
	if err != nil {
		return false, err
	}
	_, _, err = srv.GetInstance(name)
	if api.StatusErrorCheck(err, http.StatusNotFound) {
		return false, nil
	}
	return err == nil, err
}

type secretFile struct {
	path    string
	content string
}

// create makes the container stopped, pushes the secrets into it and then
// starts it, so cloud-init finds them on first boot.
func (h *host) create(ctx context.Context, name, userData string, extraConfig map[string]string, img ImageConfig, secrets []secretFile) (err error) {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	config := map[string]string{
		"cloud-init.user-data": userData,
		keyManaged:             "true",
	}
	for k, v := range extraConfig {
		config[k] = v
	}
	op, err := srv.CreateInstance(api.InstancesPost{
		Name: name,
		Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{
			Type:     "image",
			Server:   img.Server,
			Protocol: img.Protocol,
			Alias:    img.Alias,
		},
		InstancePut: api.InstancePut{
			Profiles: []string{h.cfg.Profile},
			Config:   config,
		},
	})
	if err != nil {
		return err
	}
	if err := op.WaitContext(ctx); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if derr := h.delete(context.WithoutCancel(ctx), name); derr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup: %w", derr))
			}
		}
	}()

	if err := srv.CreateInstanceFile(name, "/var/lib/devbox", incus.InstanceFileArgs{
		Type: "directory", Mode: 0o700,
	}); err != nil {
		return fmt.Errorf("mkdir /var/lib/devbox: %w", err)
	}
	for _, s := range secrets {
		if err := srv.CreateInstanceFile(name, s.path, incus.InstanceFileArgs{
			Content:   bytes.NewReader([]byte(s.content + "\n")),
			Type:      "file",
			Mode:      0o600,
			WriteMode: "overwrite",
		}); err != nil {
			return fmt.Errorf("push %s: %w", s.path, err)
		}
	}

	op, err = srv.UpdateInstanceState(name, api.InstanceStatePut{Action: "start", Timeout: -1}, "")
	if err != nil {
		return err
	}
	return op.WaitContext(ctx)
}

// delete stops and removes a container, but only one devboxd created.
func (h *host) delete(ctx context.Context, name string) error {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	in, _, err := srv.GetInstance(name)
	if err != nil {
		return err
	}
	if in.Config[keyManaged] != "true" {
		return fmt.Errorf("%s/%s was not created by devboxd", h.cfg.Name, name)
	}
	if in.StatusCode != api.Stopped {
		op, err := srv.UpdateInstanceState(name, api.InstanceStatePut{Action: "stop", Force: true, Timeout: -1}, "")
		if err != nil {
			return err
		}
		if err := op.WaitContext(ctx); err != nil {
			return err
		}
	}
	op, err := srv.DeleteInstance(name)
	if err != nil {
		return err
	}
	return op.WaitContext(ctx)
}

type hostError struct {
	Host string `json:"host"`
	Err  string `json:"error"`
}

func listAll(ctx context.Context, hosts []*host) ([]Instance, []hostError) {
	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		out  []Instance
		errs []hostError
	)
	for _, h := range hosts {
		wg.Go(func() {
			l, err := h.list(ctx)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, hostError{h.cfg.Name, err.Error()})
				return
			}
			out = append(out, l...)
		})
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Name < out[j].Name
	})
	sort.Slice(errs, func(i, j int) bool { return errs[i].Host < errs[j].Host })
	return out, errs
}
