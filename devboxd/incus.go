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
	keyImage     = "user.devboxd.image"
	// Repositories (owner/name, comma-separated) and permissions (JSON) of
	// the container's GitHub tokens.
	keyGitHubRepos = "user.devboxd.github-repos"
	keyGitHubPerms = "user.devboxd.github-permissions"
	// SHA-256 of the container's devboxd secret, and the StableID of the
	// tailnet node it registered with that secret.
	keySecretHash    = "user.devboxd.secret-sha256"
	keyTailscaleNode = "user.devboxd.tailscale-node"

	statusPath = "/var/lib/devbox/status"
	logPath    = "/var/log/cloud-init-output.log"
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
	Host        string            `json:"host"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Provision   string            `json:"provision,omitempty"`
	Tailscale   []string          `json:"tailscale_ips,omitempty"`
	CreatedBy   string            `json:"created_by,omitempty"`
	Image       string            `json:"image,omitempty"`
	Profiles    []string          `json:"profiles,omitempty"`
	CPU         string            `json:"cpu,omitempty"`
	Memory      string            `json:"memory,omitempty"`
	Disk        string            `json:"disk,omitempty"`
	Repos       string            `json:"github_repos,omitempty"`
	Permissions map[string]string `json:"github_permissions,omitempty"`
	Node        string            `json:"tailscale_node,omitempty"`
	Tokens      int               `json:"github_tokens_live"`
}

func (in *Instance) Running() bool { return in.Status == "Running" }

func toInstance(hostName string, in *api.InstanceFull, srv incus.InstanceServer) Instance {
	i := Instance{
		Host:      hostName,
		Name:      in.Name,
		Status:    in.Status,
		CreatedBy: in.Config[keyCreatedBy],
		Image:     in.Config[keyImage],
		Profiles:  in.Profiles,
		CPU:       in.Config["limits.cpu"],
		Memory:    in.Config["limits.memory"],
		Disk:      in.Devices["root"]["size"],
		Repos:     in.Config[keyGitHubRepos],
		Node:      in.Config[keyTailscaleNode],
	}
	i.Permissions, _ = parsePerms(in.Config[keyGitHubPerms])
	if in.State != nil {
		for _, a := range tailscaleAddrs(in.State) {
			i.Tailscale = append(i.Tailscale, a.String())
		}
	}
	if in.StatusCode == api.Running {
		i.Provision = readStatus(srv, in.Name)
	}
	return i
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
	for i := range all {
		if all[i].Config[keyManaged] == "true" {
			out = append(out, toInstance(h.cfg.Name, &all[i], srv))
		}
	}
	return out, nil
}

// get returns one devboxd container; any other is an error.
func (h *host) get(name string) (*Instance, error) {
	srv, err := h.connect()
	if err != nil {
		return nil, err
	}
	in, _, err := srv.GetInstanceFull(name)
	if err != nil {
		return nil, err
	}
	if in.Config[keyManaged] != "true" {
		return nil, fmt.Errorf("%s/%s was not created by devboxd", h.cfg.Name, name)
	}
	i := toInstance(h.cfg.Name, in, srv)
	return &i, nil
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

// config returns a devboxd container's config.
func (h *host) config(name string) (map[string]string, error) {
	srv, err := h.connect()
	if err != nil {
		return nil, err
	}
	in, _, err := srv.GetInstance(name)
	if err != nil {
		return nil, err
	}
	if in.Config[keyManaged] != "true" {
		return nil, fmt.Errorf("%s/%s was not created by devboxd", h.cfg.Name, name)
	}
	return in.Config, nil
}

// setConfig changes config keys of a devboxd container ("" deletes a key).
// check, if not nil, sees the current config first and may refuse; the
// ETag makes the change fail if the config changed in between.
func (h *host) setConfig(ctx context.Context, name string, set map[string]string, check func(map[string]string) error) error {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	in, etag, err := srv.GetInstance(name)
	if err != nil {
		return err
	}
	if in.Config[keyManaged] != "true" {
		return fmt.Errorf("%s/%s was not created by devboxd", h.cfg.Name, name)
	}
	if check != nil {
		if err := check(in.Config); err != nil {
			return err
		}
	}
	put := in.Writable()
	for k, v := range set {
		if v == "" {
			delete(put.Config, k)
		} else {
			put.Config[k] = v
		}
	}
	op, err := srv.UpdateInstance(name, put, etag)
	if err != nil {
		return err
	}
	return op.WaitContext(ctx)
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

// provisionLog returns the end of cloud-init's output log.
func (h *host) provisionLog(name string) (string, error) {
	srv, err := h.connect()
	if err != nil {
		return "", err
	}
	rc, _, err := srv.GetInstanceFile(name, logPath)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 16<<20))
	const tail = 64 << 10
	if len(b) > tail {
		b = b[len(b)-tail:]
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	return string(b), err
}

// exec starts a command in the container without waiting for it.
func (h *host) exec(name string, cmd ...string) error {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	_, err = srv.ExecInstance(name, api.InstanceExecPost{Command: cmd}, nil)
	return err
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

type createSpec struct {
	name     string
	profile  string
	image    ImageConfig
	userData string
	config   map[string]string // devboxd keys, limits.*; "" values are left out
	disk     string            // root disk size, "" for the profile's
	secrets  []secretFile
}

// create makes the container stopped, pushes the secrets into it and then
// starts it, so cloud-init finds them on first boot.
func (h *host) create(ctx context.Context, spec createSpec) (err error) {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	config := map[string]string{
		"cloud-init.user-data": spec.userData,
		keyManaged:             "true",
	}
	for k, v := range spec.config {
		if v != "" {
			config[k] = v
		}
	}
	devices := map[string]map[string]string{}
	if spec.disk != "" {
		// Override the profile's root disk with the same device, resized.
		p, _, err := srv.GetProfile(spec.profile)
		if err != nil {
			return err
		}
		root, ok := p.Devices["root"]
		if !ok {
			return fmt.Errorf("profile %s has no root disk to resize", spec.profile)
		}
		d := map[string]string{}
		for k, v := range root {
			d[k] = v
		}
		d["size"] = spec.disk
		devices["root"] = d
	}
	op, err := srv.CreateInstance(api.InstancesPost{
		Name: spec.name,
		Type: api.InstanceTypeContainer,
		Source: api.InstanceSource{
			Type:     "image",
			Server:   spec.image.Server,
			Protocol: spec.image.Protocol,
			Alias:    spec.image.Alias,
		},
		InstancePut: api.InstancePut{
			Profiles: []string{spec.profile},
			Config:   config,
			Devices:  devices,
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
			if derr := h.delete(context.WithoutCancel(ctx), spec.name); derr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup: %w", derr))
			}
		}
	}()

	if err := srv.CreateInstanceFile(spec.name, "/var/lib/devbox", incus.InstanceFileArgs{
		Type: "directory", Mode: 0o700,
	}); err != nil {
		return fmt.Errorf("mkdir /var/lib/devbox: %w", err)
	}
	for _, s := range spec.secrets {
		if err := srv.CreateInstanceFile(spec.name, s.path, incus.InstanceFileArgs{
			Content:   bytes.NewReader([]byte(s.content + "\n")),
			Type:      "file",
			Mode:      0o600,
			WriteMode: "overwrite",
		}); err != nil {
			return fmt.Errorf("push %s: %w", s.path, err)
		}
	}
	return h.setState(ctx, spec.name, "start")
}

// setState runs start, stop or restart. Stop and restart wait 60s for a
// clean shutdown, then force it.
func (h *host) setState(ctx context.Context, name, action string) error {
	srv, err := h.connect()
	if err != nil {
		return err
	}
	put := api.InstanceStatePut{Action: action, Timeout: -1}
	if action == "stop" || action == "restart" {
		put.Timeout = 60
	}
	op, err := srv.UpdateInstanceState(name, put, "")
	if err == nil {
		err = op.WaitContext(ctx)
	}
	if err != nil && put.Timeout > 0 {
		put.Force, put.Timeout = true, -1
		if op, err = srv.UpdateInstanceState(name, put, ""); err == nil {
			err = op.WaitContext(ctx)
		}
	}
	return err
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
