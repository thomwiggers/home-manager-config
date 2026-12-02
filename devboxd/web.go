package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type whoIser interface {
	WhoIs(ctx context.Context, remoteAddr string) (*whoIsResponse, error)
}

//go:embed templates.html
var templatesHTML string

var tmpl = template.Must(template.New("").Funcs(template.FuncMap{
	"levels": func(max string) []string { return []string{"none", "read", "write", "admin"}[:permLevel(max)+1] },
	"join":   strings.Join,
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	},
}).Parse(templatesHTML))

type job struct {
	Host    string    `json:"host"`
	Name    string    `json:"name"`
	Action  string    `json:"action"`
	State   string    `json:"state"` // running, failed
	Error   string    `json:"error,omitempty"`
	Started time.Time `json:"started"`
}

type service struct {
	cfg       *Config
	lc        whoIser
	ts        *tsClient
	gh        *ghApp // nil without github.app_id
	tokens    *tokenStore
	hosts     []*host
	byName    map[string]*host
	dnsSuffix string
	okHosts   map[string]bool
	// devboxd's URL as the containers reach it.
	selfURL string

	// host methods, replaced in tests.
	containerConfig    func(h *host, name string) (map[string]string, error)
	setContainerConfig func(ctx context.Context, h *host, name string, set map[string]string, check func(map[string]string) error) error
	deleteInstance     func(ctx context.Context, h *host, name string) error

	mu   sync.Mutex
	jobs map[string]*job // host/name
}

func newService(cfg *Config, lc whoIser, tokens *tokenStore) *service {
	s := &service{
		cfg:     cfg,
		lc:      lc,
		ts:      &tsClient{cfg: &cfg.Tailscale},
		tokens:  tokens,
		byName:  map[string]*host{},
		okHosts: map[string]bool{},
		jobs:    map[string]*job{},
		containerConfig: func(h *host, name string) (map[string]string, error) {
			return h.config(name)
		},
		setContainerConfig: func(ctx context.Context, h *host, name string, set map[string]string, check func(map[string]string) error) error {
			return h.setConfig(ctx, name, set, check)
		},
		deleteInstance: func(ctx context.Context, h *host, name string) error {
			return h.delete(ctx, name)
		},
	}
	if cfg.GitHub.AppID != "" {
		s.gh = newGHApp(&cfg.GitHub)
	}
	for _, hc := range cfg.Hosts {
		h := &host{cfg: hc}
		s.hosts = append(s.hosts, h)
		s.byName[hc.Name] = h
	}
	return s
}

func (s *service) allowHost(names ...string) {
	for _, n := range names {
		s.okHosts[strings.ToLower(n)] = true
	}
}

type ctxKey struct{}

// hostCheck admits only requests for one of our own names or addresses,
// against DNS rebinding.
func (s *service) hostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Host
		if hh, _, err := net.SplitHostPort(h); err == nil {
			h = hh
		}
		if !s.okHosts[strings.ToLower(strings.Trim(h, "[]"))] {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// auth admits only untagged nodes of an allowed user. The containers are
// tagged, so they can't use the UI or the API.
func (s *service) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, err := s.lc.WhoIs(r.Context(), r.RemoteAddr)
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if who.tagged() || !s.cfg.allowed(who.UserProfile.LoginName) {
			log.Printf("denied %s (%s, node %s)", r.RemoteAddr, who.UserProfile.LoginName, who.Node.Name)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, who.UserProfile.LoginName)))
	})
}

func login(r *http.Request) string { s, _ := r.Context().Value(ctxKey{}).(string); return s }

func (s *service) routes() http.Handler {
	ui := http.NewServeMux()
	ui.HandleFunc("GET /{$}", s.index)
	ui.HandleFunc("POST /create", s.formCreate)
	ui.HandleFunc("GET /c/{host}/{name}", s.detail)
	ui.HandleFunc("POST /c/{host}/{name}/{action}", s.formAction)
	ui.HandleFunc("GET /api/instances", s.apiList)
	ui.HandleFunc("POST /api/instances", s.apiCreate)
	ui.HandleFunc("GET /api/instances/{host}/{name}", s.apiGet)
	ui.HandleFunc("POST /api/instances/{host}/{name}/{action}", s.apiAction)
	ui.HandleFunc("DELETE /api/instances/{host}/{name}", s.apiDelete)

	top := http.NewServeMux()
	top.HandleFunc("POST /v1/register", s.register)
	top.HandleFunc("POST /v1/github-token", s.githubToken)
	// Rejects cross-site browser requests (Sec-Fetch-Site / Origin), which
	// would otherwise carry the user's tailnet identity.
	top.Handle("/", s.auth(http.NewCrossOriginProtection().Handler(ui)))
	return s.hostCheck(top)
}

// --- creation -------------------------------------------------------------

type createReq struct {
	Host         string            `json:"host"`
	Name         string            `json:"name"`
	Image        string            `json:"image"`
	Profile      string            `json:"profile"`
	CPU          string            `json:"cpu"`
	Memory       string            `json:"memory"`
	Disk         string            `json:"disk"`
	TailscaleSSH *bool             `json:"tailscale_ssh"`
	Claude       *bool             `json:"claude"`
	Repos        string            `json:"github_repos"`
	Permissions  map[string]string `json:"github_permissions"`
}

var (
	cpuRE  = regexp.MustCompile(`^([1-9][0-9]{0,2}|[0-9]{1,3}-[0-9]{1,3})$`)
	sizeRE = regexp.MustCompile(`^[1-9][0-9]{0,5}(MiB|GiB|TiB)$`)
)

type plan struct {
	h      *host
	req    createReq
	image  ImageConfig
	ssh    bool
	claude bool
	owner  string
	repos  []string
	perms  map[string]string
}

func (s *service) validateCreate(req createReq) (*plan, error) {
	p := &plan{req: req, ssh: s.cfg.Tailscale.SSH, claude: s.cfg.Claude.TokenFile != ""}
	var ok bool
	if p.h, ok = s.byName[req.Host]; !ok {
		return nil, fmt.Errorf("unknown host %q", req.Host)
	}
	if !nameRE.MatchString(req.Name) {
		return nil, fmt.Errorf("invalid name %q: lower-case letters, digits and '-', starting with a letter", req.Name)
	}
	if req.Profile == "" {
		p.req.Profile = p.h.cfg.Profiles[0]
	} else if !slices.Contains(p.h.cfg.Profiles, req.Profile) {
		return nil, fmt.Errorf("profile %q is not offered on %s", req.Profile, req.Host)
	}
	if req.Image == "" {
		p.image = s.cfg.Images[0]
	} else if p.image, ok = s.cfg.image(req.Image); !ok {
		return nil, fmt.Errorf("unknown image %q", req.Image)
	}
	if req.CPU != "" && !cpuRE.MatchString(req.CPU) {
		return nil, fmt.Errorf("invalid CPU limit %q (a count, or a range like 0-3)", req.CPU)
	}
	for _, v := range []string{req.Memory, req.Disk} {
		if v != "" && !sizeRE.MatchString(v) {
			return nil, fmt.Errorf("invalid size %q (e.g. 8GiB)", v)
		}
	}
	if req.TailscaleSSH != nil {
		p.ssh = *req.TailscaleSSH
	}
	if req.Claude != nil {
		if *req.Claude && s.cfg.Claude.TokenFile == "" {
			return nil, errors.New("no claude.token_file is configured")
		}
		p.claude = *req.Claude
	}
	var err error
	if p.owner, p.repos, p.perms, err = s.validateGitHub(req.Repos, req.Permissions); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *service) validateGitHub(repos string, perms map[string]string) (string, []string, map[string]string, error) {
	owner, names, err := parseRepos(repos, s.cfg.GitHub.AllowedOwners)
	if err != nil || owner == "" {
		return "", nil, nil, err
	}
	if s.gh == nil {
		return "", nil, nil, errors.New("GitHub repositories given, but no github.app_id is configured")
	}
	p, err := s.cfg.GitHub.checkPerms(perms)
	return owner, names, p, err
}

func joinRepos(owner string, repos []string) string {
	if owner == "" {
		return ""
	}
	return owner + "/" + strings.Join(repos, ","+owner+"/")
}

func (s *service) startCreate(by string, req createReq) error {
	p, err := s.validateCreate(req)
	if err != nil {
		return err
	}
	log.Printf("%s: create %s/%s %+v", by, p.h.cfg.Name, req.Name, req)
	return s.runJob("creating", p.h.cfg.Name, req.Name, func(ctx context.Context) error {
		return s.create(ctx, by, p)
	})
}

func (s *service) create(ctx context.Context, by string, p *plan) error {
	name := p.req.Name
	// The name becomes the tailnet hostname, so keep it unique across hosts.
	for _, o := range s.hosts {
		if ok, err := o.exists(name); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("%s already exists on %s", name, o.cfg.Name)
		}
	}
	ud, err := userData(s.cfg, s.selfURL, userDataOpts{SSH: p.ssh, GitHub: s.gh != nil})
	if err != nil {
		return err
	}
	secret, hash := newContainerSecret(p.h.cfg.Name, name)
	spec := createSpec{
		name:     name,
		profile:  p.req.Profile,
		image:    p.image,
		userData: ud,
		disk:     p.req.Disk,
		config: map[string]string{
			keyCreatedBy:    by,
			keyImage:        p.image.Name,
			keySecretHash:   hash,
			"limits.cpu":    p.req.CPU,
			"limits.memory": p.req.Memory,
		},
		secrets: []secretFile{{"/var/lib/devbox/devboxd-secret", secret}},
	}
	if p.claude {
		v, err := readSecret(s.cfg.Claude.TokenFile)
		if err != nil {
			return err
		}
		spec.secrets = append(spec.secrets, secretFile{"/var/lib/devbox/claude-oauth-token", v})
	}
	if p.owner != "" {
		// Fail now, not in cloud-init, if the app can't cover the repositories.
		t, err := s.gh.mint(ctx, p.owner, p.repos, p.perms)
		if err != nil {
			return err
		}
		if err := s.gh.revoke(ctx, t.Token); err != nil {
			log.Printf("revoking test token: %v", err)
		}
		b, _ := json.Marshal(p.perms)
		spec.config[keyGitHubRepos] = joinRepos(p.owner, p.repos)
		spec.config[keyGitHubPerms] = string(b)
	}
	key, err := s.ts.createAuthKey(ctx, name)
	if err != nil {
		return err
	}
	spec.secrets = append(spec.secrets, secretFile{"/var/lib/devbox/tailscale-authkey", key.Key})
	// A deleted container of the same name left its key blocked.
	s.tokens.unblock(p.h.cfg.Name + "/" + name)
	if err := p.h.create(ctx, spec); err != nil {
		if rerr := s.ts.revokeKey(context.WithoutCancel(ctx), key.ID); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revoking auth key %s: %w", key.ID, rerr))
		}
		return err
	}
	return nil
}

// --- lifecycle --------------------------------------------------------------

// runJob runs fn in the background; a host/name has one job at a time.
// Finished jobs are dropped, failed ones kept until the next attempt.
func (s *service) runJob(action, hostName, name string, fn func(context.Context) error) error {
	key := hostName + "/" + name
	s.mu.Lock()
	if j, ok := s.jobs[key]; ok && j.State == "running" {
		s.mu.Unlock()
		return fmt.Errorf("%s: already %s", key, j.Action)
	}
	j := &job{Host: hostName, Name: name, Action: action, State: "running", Started: time.Now()}
	s.jobs[key] = j
	s.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		err := fn(ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			log.Printf("%s %s: %v", action, key, err)
			j.State, j.Error = "failed", err.Error()
			return
		}
		log.Printf("%s %s: done", action, key)
		delete(s.jobs, key)
	}()
	return nil
}

func (s *service) lookup(hostName, name string) (*host, error) {
	h, ok := s.byName[hostName]
	if !ok {
		return nil, fmt.Errorf("unknown host %q", hostName)
	}
	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("invalid name %q", name)
	}
	return h, nil
}

var stateActions = map[string]string{"start": "starting", "stop": "stopping", "restart": "restarting"}

func (s *service) startState(by, hostName, name, action string) error {
	h, err := s.lookup(hostName, name)
	if err != nil {
		return err
	}
	verb, ok := stateActions[action]
	if !ok {
		return fmt.Errorf("unknown action %q", action)
	}
	log.Printf("%s: %s %s/%s", by, action, hostName, name)
	return s.runJob(verb, hostName, name, func(ctx context.Context) error {
		if _, err := s.containerConfig(h, name); err != nil {
			return err
		}
		return h.setState(ctx, name, action)
	})
}

// startDelete deletes the container and what it was given: it revokes the
// GitHub tokens devboxd issued to it and removes its tailnet node. Tokens
// stay blocked for the name until a new container takes it.
func (s *service) startDelete(by, hostName, name string) error {
	h, err := s.lookup(hostName, name)
	if err != nil {
		return err
	}
	log.Printf("%s: delete %s/%s", by, hostName, name)
	return s.runJob("deleting", hostName, name, func(ctx context.Context) error {
		return s.delete(ctx, h, name)
	})
}

func (s *service) delete(ctx context.Context, h *host, name string) error {
	var errs []error
	revoke, err := s.tokens.block(h.cfg.Name + "/" + name)
	if err != nil {
		errs = append(errs, err)
	}
	if s.gh != nil {
		if err := s.gh.revokeAll(ctx, revoke); err != nil {
			errs = append(errs, fmt.Errorf("revoking GitHub tokens: %w", err))
		}
	}
	config, err := s.containerConfig(h, name)
	if err != nil {
		// Gone already (an earlier delete failed later on): still clean up
		// the tailnet below.
		log.Printf("delete %s/%s: %v", h.cfg.Name, name, err)
	} else if err := s.deleteInstance(ctx, h, name); err != nil {
		return errors.Join(append(errs, err)...)
	}
	if node := config[keyTailscaleNode]; node != "" {
		err = s.ts.deleteNode(ctx, node)
	} else {
		err = s.ts.deleteDevicesByHostname(ctx, name)
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("removing the tailnet node: %w", err))
	}
	return errors.Join(errs...)
}

// startGitHub changes a container's repositories and permissions (no
// repositories: no GitHub access). The tokens issued so far are revoked;
// the container then fetches one with the new scope, or drops its copy.
func (s *service) startGitHub(by, hostName, name, repos string, perms map[string]string) error {
	h, err := s.lookup(hostName, name)
	if err != nil {
		return err
	}
	owner, names, p, err := s.validateGitHub(repos, perms)
	if err != nil {
		return err
	}
	log.Printf("%s: GitHub of %s/%s: %q %v", by, hostName, name, repos, p)
	return s.runJob("changing GitHub access", hostName, name, func(ctx context.Context) error {
		return s.setGitHub(ctx, h, name, owner, names, p)
	})
}

func (s *service) setGitHub(ctx context.Context, h *host, name, owner string, repos []string, perms map[string]string) error {
	key := h.cfg.Name + "/" + name
	if owner != "" {
		// Fail before revoking anything if the app can't cover them.
		t, err := s.gh.mint(ctx, owner, repos, perms)
		if err != nil {
			return err
		}
		s.gh.revoke(ctx, t.Token)
	}
	revoke, err := s.tokens.block(key)
	defer s.tokens.unblock(key)
	if err != nil {
		return err
	}
	if s.gh != nil {
		if err := s.gh.revokeAll(ctx, revoke); err != nil {
			return fmt.Errorf("revoking GitHub tokens: %w", err)
		}
	}
	set := map[string]string{keyGitHubRepos: joinRepos(owner, repos), keyGitHubPerms: ""}
	if owner != "" {
		b, _ := json.Marshal(perms)
		set[keyGitHubPerms] = string(b)
	}
	if err := s.setContainerConfig(ctx, h, name, set, nil); err != nil {
		return err
	}
	s.tokens.unblock(key)
	// Best effort: otherwise the timer catches up within 20 minutes.
	if err := h.exec(name, "systemctl", "start", "--no-block", "devbox-gh-token.service"); err != nil {
		log.Printf("refreshing the GitHub token in %s: %v", key, err)
	}
	return nil
}

// --- views ------------------------------------------------------------------

type listing struct {
	Instances []Instance  `json:"instances"`
	Errors    []hostError `json:"errors,omitempty"`
	Jobs      []job       `json:"jobs,omitempty"`
}

func (s *service) jobsFor(key string) []job {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []job
	for k, j := range s.jobs {
		if key == "" || k == key {
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Started.Before(out[j].Started) })
	return out
}

func (s *service) list(ctx context.Context) listing {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	l := listing{}
	l.Instances, l.Errors = listAll(ctx, s.hosts)
	for i := range l.Instances {
		l.Instances[i].Tokens = s.tokens.count(l.Instances[i].Host + "/" + l.Instances[i].Name)
	}
	l.Jobs = s.jobsFor("")
	return l
}

type permChoice struct {
	Name, Max, Value string
}

// permChoices lists the configurable permissions with cur's levels (the
// maximum when cur is nil).
func (s *service) permChoices(cur map[string]string) []permChoice {
	var out []permChoice
	for k, max := range s.cfg.GitHub.Permissions {
		v := max
		if cur != nil {
			if v = cur[k]; v == "" {
				v = "none"
			}
		}
		out = append(out, permChoice{k, max, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *service) render(w http.ResponseWriter, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Print(err)
	}
}

func (s *service) common(r *http.Request) map[string]any {
	return map[string]any{
		"User":      login(r),
		"DNSSuffix": s.dnsSuffix,
		"Account":   s.cfg.User,
		"GitHub":    s.gh != nil,
		"Claude":    s.cfg.Claude.TokenFile != "",
	}
}

func (s *service) index(w http.ResponseWriter, r *http.Request) {
	d := s.common(r)
	d["Listing"] = s.list(r.Context())
	d["Hosts"] = s.cfg.Hosts
	d["Images"] = s.cfg.Images
	d["SSH"] = s.cfg.Tailscale.SSH
	d["Perms"] = s.permChoices(nil)
	s.render(w, "index", d)
}

func (s *service) detail(w http.ResponseWriter, r *http.Request) {
	h, err := s.lookup(r.PathValue("host"), r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	name := r.PathValue("name")
	key := h.cfg.Name + "/" + name
	d := s.common(r)
	d["Jobs"] = s.jobsFor(key)
	d["HostName"], d["Name"] = h.cfg.Name, name
	in, err := h.get(name)
	if err != nil {
		d["Error"] = err.Error()
		s.render(w, "instance", d)
		return
	}
	in.Tokens = s.tokens.count(key)
	d["I"] = in
	d["Perms"] = s.permChoices(in.Permissions)
	if in.Running() {
		if l, err := h.provisionLog(name); err == nil {
			d["Log"] = l
		}
	}
	s.render(w, "instance", d)
}

func formPerms(r *http.Request) map[string]string {
	p := map[string]string{}
	for k, vs := range r.PostForm {
		if name, ok := strings.CutPrefix(k, "perm_"); ok && len(vs) > 0 {
			p[name] = vs[0]
		}
	}
	return p
}

func (s *service) formCreate(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	hostName, profile, _ := strings.Cut(r.PostFormValue("target"), "/")
	ssh, claude := r.PostFormValue("tailscale_ssh") == "on", r.PostFormValue("claude") == "on"
	req := createReq{
		Host: hostName, Profile: profile, Name: r.PostFormValue("name"), Image: r.PostFormValue("image"),
		CPU: r.PostFormValue("cpu"), Memory: r.PostFormValue("memory"), Disk: r.PostFormValue("disk"),
		TailscaleSSH: &ssh, Claude: &claude,
		Repos: r.PostFormValue("repos"), Permissions: formPerms(r),
	}
	if err := s.startCreate(login(r), req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/c/"+hostName+"/"+req.Name, http.StatusSeeOther)
}

func (s *service) doAction(by, hostName, name, action, repos string, perms map[string]string) error {
	switch action {
	case "delete":
		return s.startDelete(by, hostName, name)
	case "github":
		return s.startGitHub(by, hostName, name, repos, perms)
	default:
		return s.startState(by, hostName, name, action)
	}
}

func (s *service) formAction(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	hostName, name, action := r.PathValue("host"), r.PathValue("name"), r.PathValue("action")
	repos := r.PostFormValue("repos")
	if r.PostFormValue("remove") != "" {
		repos = ""
	}
	if err := s.doAction(login(r), hostName, name, action, repos, formPerms(r)); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	target := "/c/" + hostName + "/" + name
	if action == "delete" {
		target = "/"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// --- JSON API ----------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func jsonErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		jsonErr(w, http.StatusBadRequest, err)
		return false
	}
	return true
}

func (s *service) apiList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.list(r.Context()))
}

func (s *service) apiGet(w http.ResponseWriter, r *http.Request) {
	h, err := s.lookup(r.PathValue("host"), r.PathValue("name"))
	if err != nil {
		jsonErr(w, http.StatusNotFound, err)
		return
	}
	in, err := h.get(r.PathValue("name"))
	if err != nil {
		jsonErr(w, http.StatusNotFound, err)
		return
	}
	key := h.cfg.Name + "/" + in.Name
	in.Tokens = s.tokens.count(key)
	writeJSON(w, http.StatusOK, map[string]any{"instance": in, "jobs": s.jobsFor(key)})
}

func (s *service) apiCreate(w http.ResponseWriter, r *http.Request) {
	var req createReq
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.startCreate(login(r), req); err != nil {
		jsonErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "creating"})
}

func (s *service) apiAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repos       string            `json:"github_repos"`
		Permissions map[string]string `json:"github_permissions"`
	}
	switch action := r.PathValue("action"); action {
	case "delete":
		jsonErr(w, http.StatusMethodNotAllowed, errors.New("use DELETE"))
		return
	case "github":
		if !decodeJSON(w, r, &body) {
			return
		}
	}
	if err := s.doAction(login(r), r.PathValue("host"), r.PathValue("name"), r.PathValue("action"), body.Repos, body.Permissions); err != nil {
		jsonErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": r.PathValue("action")})
}

func (s *service) apiDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.startDelete(login(r), r.PathValue("host"), r.PathValue("name")); err != nil {
		jsonErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
}
