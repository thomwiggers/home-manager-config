package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"log"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// The containers fetch their GitHub tokens from POST /v1/github-token.
// A request must pass three checks, each enough to stop a different attack:
//
//   - it comes from a tailnet node with one of tailscale.tags (WhoIs), so
//     nothing outside the containers can ask;
//   - it carries the container's secret, a root-only file pushed at
//     creation whose hash is in the instance config, so other processes
//     in the container (Claude Code's sandbox) can't ask;
//   - its tailnet source address is on that container's tailscale0 as
//     Incus sees it, so a secret copied out of the container is useless
//     elsewhere. The address is bound to the sending node's WireGuard key.
//
// Deleting the container removes the hash: no new tokens, and the last one
// expires within the hour.

// newContainerSecret returns the bearer secret for a container and the hash
// stored in its config. The secret names the container, so the endpoint
// knows which one to check.
func newContainerSecret(hostName, name string) (secret, hash string) {
	secret = hostName + "." + name + "." + rand.Text()
	sum := sha256.Sum256([]byte(secret))
	return secret, hex.EncodeToString(sum[:])
}

func (s *service) githubToken(w http.ResponseWriter, r *http.Request) {
	deny := func(why string, args ...any) {
		log.Printf("github-token from %s denied: "+why, append([]any{r.RemoteAddr}, args...)...)
		http.Error(w, "forbidden", http.StatusForbidden)
	}
	if s.gh == nil {
		http.Error(w, "GitHub is not configured", http.StatusNotFound)
		return
	}
	who, err := s.lc.WhoIs(r.Context(), r.RemoteAddr)
	if err != nil {
		deny("whois: %v", err)
		return
	}
	if !slices.ContainsFunc(who.Node.Tags, func(t string) bool { return slices.Contains(s.cfg.Tailscale.Tags, t) }) {
		deny("node %s is not tagged %v", who.Node.Name, s.cfg.Tailscale.Tags)
		return
	}
	secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		deny("no bearer secret")
		return
	}
	parts := strings.SplitN(secret, ".", 3)
	if len(parts) != 3 {
		deny("malformed secret")
		return
	}
	h, ok := s.byName[parts[0]]
	if !ok || !nameRE.MatchString(parts[1]) {
		deny("unknown container %s/%s", parts[0], parts[1])
		return
	}
	name := parts[1]
	config, addrs, err := s.identity(h, name)
	if err != nil {
		deny("%s/%s: %v", h.cfg.Name, name, err)
		return
	}
	sum := sha256.Sum256([]byte(secret))
	want, err := hex.DecodeString(config[keySecretHash])
	if err != nil || subtle.ConstantTimeCompare(sum[:], want) != 1 {
		deny("%s/%s: wrong secret", h.cfg.Name, name)
		return
	}
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !slices.Contains(addrs, ap.Addr().Unmap()) {
		deny("%s/%s: source address is not on the container's tailscale0 (%v)", h.cfg.Name, name, addrs)
		return
	}
	// Re-checked, so tightening allowed_owners applies to existing containers.
	owner, repos, err := parseRepos(config[keyGitHubRepos], s.cfg.GitHub.AllowedOwners)
	if err != nil || owner == "" {
		deny("%s/%s: repositories %q: %v", h.cfg.Name, name, config[keyGitHubRepos], err)
		return
	}
	t, err := s.gh.mint(r.Context(), owner, repos)
	if err != nil {
		log.Printf("github-token for %s/%s: %v", h.cfg.Name, name, err)
		http.Error(w, "minting the token failed", http.StatusBadGateway)
		return
	}
	log.Printf("github-token for %s/%s: %s, expires %s", h.cfg.Name, name, config[keyGitHubRepos], t.ExpiresAt)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(t.Token + "\n"))
}
