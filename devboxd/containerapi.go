package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
)

// The containers call two endpoints, both authenticated by
//
//   - a tailnet node with one of tailscale.tags (WhoIs), so nothing outside
//     the containers can ask; and
//   - the container's secret: random, a root-only file pushed at creation,
//     its SHA-256 in the instance config. It names the container, so other
//     processes in the container (Claude Code's sandbox) can't ask.
//
// POST /v1/register, right after `tailscale up`, binds the container to the
// node it calls from: devboxd stores the node's StableID, as tailscaled
// reports it, in the instance config. That is what deleting the container
// removes from the tailnet (not a hostname the container chose).
//
// POST /v1/github-token also requires the call to come from that
// registered node, so a secret copied out of the container is useless.

// newContainerSecret returns the bearer secret for a container and the hash
// stored in its config.
func newContainerSecret(hostName, name string) (secret, hash string) {
	secret = hostName + "." + name + "." + rand.Text()
	sum := sha256.Sum256([]byte(secret))
	return secret, hex.EncodeToString(sum[:])
}

type caller struct {
	h      *host
	name   string
	key    string // host/name
	node   string // StableID of the calling node
	config map[string]string
}

var errDenied = errors.New("denied")

// containerAuth checks the tag and the secret; the caller checks the node.
func (s *service) containerAuth(r *http.Request) (*caller, error) {
	who, err := s.lc.WhoIs(r.Context(), r.RemoteAddr)
	if err != nil {
		return nil, fmt.Errorf("whois: %w", err)
	}
	if !slices.ContainsFunc(who.Node.Tags, func(t string) bool { return slices.Contains(s.cfg.Tailscale.Tags, t) }) {
		return nil, fmt.Errorf("node %s is not tagged %v", who.Node.Name, s.cfg.Tailscale.Tags)
	}
	secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, errors.New("no bearer secret")
	}
	parts := strings.SplitN(secret, ".", 3)
	if len(parts) != 3 {
		return nil, errors.New("malformed secret")
	}
	h, ok := s.byName[parts[0]]
	if !ok || !nameRE.MatchString(parts[1]) {
		return nil, fmt.Errorf("unknown container %s/%s", parts[0], parts[1])
	}
	c := &caller{h: h, name: parts[1], key: h.cfg.Name + "/" + parts[1], node: who.Node.StableID}
	if c.config, err = s.containerConfig(h, c.name); err != nil {
		return nil, fmt.Errorf("%s: %w", c.key, err)
	}
	sum := sha256.Sum256([]byte(secret))
	want, err := hex.DecodeString(c.config[keySecretHash])
	if err != nil || subtle.ConstantTimeCompare(sum[:], want) != 1 {
		return nil, fmt.Errorf("%s: wrong secret", c.key)
	}
	return c, nil
}

func (s *service) deny(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s from %s denied: %v", r.URL.Path, r.RemoteAddr, err)
	http.Error(w, "forbidden", http.StatusForbidden)
}

func (s *service) register(w http.ResponseWriter, r *http.Request) {
	c, err := s.containerAuth(r)
	if err != nil {
		s.deny(w, r, err)
		return
	}
	if c.config[keyTailscaleNode] == c.node {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Under the ETag, so two concurrent first registrations can't both win.
	err = s.setContainerConfig(r.Context(), c.h, c.name, map[string]string{keyTailscaleNode: c.node},
		func(cur map[string]string) error {
			if n := cur[keyTailscaleNode]; n != "" && n != c.node {
				return fmt.Errorf("%s is registered as node %s, not %s", c.key, n, c.node)
			}
			return nil
		})
	if err != nil {
		s.deny(w, r, err)
		return
	}
	log.Printf("%s registered as tailnet node %s", c.key, c.node)
	w.WriteHeader(http.StatusNoContent)
}

func (s *service) githubToken(w http.ResponseWriter, r *http.Request) {
	if s.gh == nil {
		http.Error(w, "GitHub is not configured", http.StatusNotFound)
		return
	}
	c, err := s.containerAuth(r)
	if err != nil {
		s.deny(w, r, err)
		return
	}
	if n := c.config[keyTailscaleNode]; n == "" || n != c.node {
		s.deny(w, r, fmt.Errorf("%s: call from node %s, registered %q", c.key, c.node, n))
		return
	}
	if s.tokens.isBlocked(c.key) {
		s.deny(w, r, fmt.Errorf("%s is being changed or deleted", c.key))
		return
	}
	// Re-checked against the configuration, so tightening allowed_owners
	// or permissions applies to existing containers.
	owner, repos, err := parseRepos(c.config[keyGitHubRepos], s.cfg.GitHub.AllowedOwners)
	if err == nil && owner == "" {
		// No access (any more): the container drops its copy.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var perms map[string]string
	if err == nil {
		if perms, err = parsePerms(c.config[keyGitHubPerms]); err == nil {
			perms, err = s.cfg.GitHub.checkPerms(perms)
		}
	}
	if err != nil {
		s.deny(w, r, fmt.Errorf("%s: GitHub access: %w", c.key, err))
		return
	}
	t, err := s.gh.mint(r.Context(), owner, repos, perms)
	if err != nil {
		log.Printf("github-token for %s: %v", c.key, err)
		http.Error(w, "minting the token failed", http.StatusBadGateway)
		return
	}
	revoke, ok, err := s.tokens.add(c.key, issuedToken{t.Token, t.ExpiresAt})
	if err != nil {
		log.Printf("recording GitHub token for %s: %v", c.key, err)
	}
	if len(revoke) > 0 {
		go func() {
			if err := s.gh.revokeAll(context.Background(), revoke); err != nil {
				log.Printf("revoking old GitHub tokens of %s: %v", c.key, err)
			}
		}()
	}
	if !ok {
		s.deny(w, r, fmt.Errorf("%s was blocked while minting", c.key))
		return
	}
	log.Printf("github-token for %s: %s %v, expires %s", c.key, c.config[keyGitHubRepos], perms, t.ExpiresAt)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(t.Token + "\n"))
}
