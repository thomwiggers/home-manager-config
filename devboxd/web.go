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
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/tailscale/apitype"
)

type whoIser interface {
	WhoIs(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error)
}

//go:embed index.html
var indexHTML string

var indexTmpl = template.Must(template.New("index").Parse(indexHTML))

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
	hosts     []*host
	byName    map[string]*host
	dnsSuffix string
	okHosts   map[string]bool
	gh        *ghApp // nil without github.app_id
	// devboxd's URL as the containers reach it.
	selfURL string
	// host.identity, replaced in tests.
	identity func(h *host, name string) (map[string]string, []netip.Addr, error)

	mu   sync.Mutex
	jobs map[string]*job // host/name
}

func newService(cfg *Config, lc whoIser) *service {
	s := &service{
		cfg:     cfg,
		lc:      lc,
		ts:      &tsClient{cfg: &cfg.Tailscale},
		byName:  map[string]*host{},
		okHosts: map[string]bool{},
		jobs:    map[string]*job{},
		identity: func(h *host, name string) (map[string]string, []netip.Addr, error) {
			return h.identity(name)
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
		if who.Node.IsTagged() || !s.cfg.allowed(who.UserProfile.LoginName) {
			log.Printf("denied %s (%s, node %s)", r.RemoteAddr, who.UserProfile.LoginName, who.Node.Name)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, who.UserProfile.LoginName)))
	})
}

func login(r *http.Request) string { s, _ := r.Context().Value(ctxKey{}).(string); return s }

func (s *service) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /create", s.formAction(s.startCreate))
	mux.HandleFunc("POST /delete", s.formAction(s.startDelete))
	mux.HandleFunc("GET /api/instances", s.apiList)
	mux.HandleFunc("POST /api/instances", s.apiCreate)
	mux.HandleFunc("DELETE /api/instances/{host}/{name}", s.apiDelete)
	// Rejects cross-site browser requests (Sec-Fetch-Site / Origin), which
	// would otherwise carry the user's tailnet identity.
	top := http.NewServeMux()
	top.HandleFunc("POST /v1/github-token", s.githubToken)
	top.Handle("/", s.auth(http.NewCrossOriginProtection().Handler(mux)))
	return s.hostCheck(top)
}

type listing struct {
	Instances []Instance  `json:"instances"`
	Errors    []hostError `json:"errors,omitempty"`
	Jobs      []job       `json:"jobs,omitempty"`
}

func (s *service) list(ctx context.Context) listing {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	l := listing{}
	l.Instances, l.Errors = listAll(ctx, s.hosts)
	s.mu.Lock()
	for _, j := range s.jobs {
		l.Jobs = append(l.Jobs, *j)
	}
	s.mu.Unlock()
	sort.Slice(l.Jobs, func(i, j int) bool { return l.Jobs[i].Started.Before(l.Jobs[j].Started) })
	return l
}

func (s *service) index(w http.ResponseWriter, r *http.Request) {
	var hosts []string
	for _, h := range s.hosts {
		hosts = append(hosts, h.cfg.Name)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := indexTmpl.Execute(w, map[string]any{
		"Listing":   s.list(r.Context()),
		"Hosts":     hosts,
		"User":      login(r),
		"DNSSuffix": s.dnsSuffix,
		"Account":   s.cfg.User,
		"GitHub":    s.gh != nil,
	}); err != nil {
		log.Print(err)
	}
}

func (s *service) formAction(start func(by, host, name, repos string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := start(login(r), r.FormValue("host"), r.FormValue("name"), r.FormValue("repos")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func (s *service) apiList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.list(r.Context()))
}

func (s *service) apiCreate(w http.ResponseWriter, r *http.Request) {
	var req struct{ Host, Name, Repos string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.startCreate(login(r), req.Host, req.Name, req.Repos); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "creating"})
}

func (s *service) apiDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.startDelete(login(r), r.PathValue("host"), r.PathValue("name"), ""); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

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

func (s *service) startCreate(by, hostName, name, repos string) error {
	h, ok := s.byName[hostName]
	if !ok {
		return fmt.Errorf("unknown host %q", hostName)
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid name %q: lower-case letters, digits and '-', starting with a letter", name)
	}
	owner, names, err := parseRepos(repos, s.cfg.GitHub.AllowedOwners)
	if err != nil {
		return err
	}
	if owner != "" && s.gh == nil {
		return errors.New("GitHub repositories given, but no github.app_id is configured")
	}
	log.Printf("%s: create %s/%s (GitHub: %s)", by, hostName, name, repos)
	return s.runJob("creating", hostName, name, func(ctx context.Context) error {
		return s.create(ctx, by, h, name, owner, names)
	})
}

func (s *service) create(ctx context.Context, by string, h *host, name, owner string, repos []string) error {
	// The name becomes the tailnet hostname, so keep it unique across hosts.
	for _, o := range s.hosts {
		if ok, err := o.exists(name); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("%s already exists on %s", name, o.cfg.Name)
		}
	}
	ud, err := userData(s.cfg, s.selfURL)
	if err != nil {
		return err
	}
	extra := map[string]string{keyCreatedBy: by}
	var secrets []secretFile
	if v, err := readSecret(s.cfg.Claude.TokenFile); err != nil {
		return err
	} else if v != "" {
		secrets = append(secrets, secretFile{"/var/lib/devbox/claude-oauth-token", v})
	}
	if owner != "" {
		// Fail now, not in cloud-init, if the app can't cover the repositories.
		t, err := s.gh.mint(ctx, owner, repos)
		if err != nil {
			return err
		}
		if err := s.gh.revoke(ctx, t.Token); err != nil {
			log.Printf("revoking test token: %v", err)
		}
		secret, hash := newContainerSecret(h.cfg.Name, name)
		secrets = append(secrets, secretFile{"/var/lib/devbox/devboxd-secret", secret})
		extra[keySecretHash] = hash
		extra[keyGitHubRepos] = owner + "/" + strings.Join(repos, ","+owner+"/")
	}
	key, err := s.ts.createAuthKey(ctx, name)
	if err != nil {
		return err
	}
	secrets = append(secrets, secretFile{"/var/lib/devbox/tailscale-authkey", key.Key})
	img := s.cfg.Image
	if h.cfg.Image != nil {
		img = *h.cfg.Image
	}
	if err := h.create(ctx, name, ud, extra, img, secrets); err != nil {
		if rerr := s.ts.revokeKey(context.WithoutCancel(ctx), key.ID); rerr != nil {
			err = errors.Join(err, fmt.Errorf("revoking auth key %s: %w", key.ID, rerr))
		}
		return err
	}
	return nil
}

func (s *service) startDelete(by, hostName, name, _ string) error {
	h, ok := s.byName[hostName]
	if !ok {
		return fmt.Errorf("unknown host %q", hostName)
	}
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	log.Printf("%s: delete %s/%s", by, hostName, name)
	return s.runJob("deleting", hostName, name, func(ctx context.Context) error {
		if err := h.delete(ctx, name); err != nil {
			return err
		}
		if s.cfg.Tailscale.DeleteDevices {
			return s.ts.deleteDevices(ctx, name)
		}
		return nil
	})
}
