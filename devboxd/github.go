package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub App installation tokens: minted per request, limited to one
// container's repositories and to the configured permissions, valid for an
// hour. GitHub enforces the scope; devboxd only decides who gets one.

const ghAPI = "https://api.github.com"

var (
	ghOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghRepoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

type ghApp struct {
	cfg  *GitHubConfig
	base string // API base URL, overridden in tests
	hc   *http.Client

	mu            sync.Mutex
	installations map[string]int64 // owner -> installation ID
}

func newGHApp(cfg *GitHubConfig) *ghApp {
	return &ghApp{cfg: cfg, base: ghAPI, hc: &http.Client{Timeout: 30 * time.Second}, installations: map[string]int64{}}
}

// parseRepos turns "owner/a, owner/b" into the owner and repository names.
// One installation token covers one owner, so all must share it.
func parseRepos(s string, allowedOwners []string) (owner string, names []string, err error) {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		o, n, ok := strings.Cut(f, "/")
		if !ok || !ghOwnerRE.MatchString(o) || !ghRepoRE.MatchString(n) || n == "." || n == ".." {
			return "", nil, fmt.Errorf("invalid repository %q (want owner/name)", f)
		}
		if owner == "" {
			owner = o
		} else if !strings.EqualFold(owner, o) {
			return "", nil, fmt.Errorf("repositories must share one owner (%s, %s)", owner, o)
		}
		names = append(names, n)
	}
	if owner != "" && len(allowedOwners) > 0 && !containsFold(allowedOwners, owner) {
		return "", nil, fmt.Errorf("owner %s is not in github.allowed_owners", owner)
	}
	return owner, names, nil
}

func containsFold(l []string, s string) bool {
	for _, x := range l {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func (g *ghApp) jwt(now time.Time) (string, error) {
	b, err := os.ReadFile(g.cfg.PrivateKeyFile)
	if err != nil {
		return "", err
	}
	key, err := parseRSAKey(b)
	if err != nil {
		return "", fmt.Errorf("%s: %w", g.cfg.PrivateKeyFile, err)
	}
	return signJWT(key, g.cfg.AppID, now)
}

func parseRSAKey(b []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("not an RSA key")
	}
	return rk, nil
}

// signJWT makes the app's RS256 JWT: backdated a minute for clock skew,
// valid for nine (GitHub allows ten).
func signJWT(key *rsa.PrivateKey, iss string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": iss,
	})
	msg := enc.EncodeToString(hdr) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return msg + "." + enc.EncodeToString(sig), nil
}

func (g *ghApp) do(ctx context.Context, method, path, bearer string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+bearer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("GitHub %s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

func (g *ghApp) installation(ctx context.Context, jwt, owner, repo string) (int64, error) {
	key := strings.ToLower(owner)
	g.mu.Lock()
	id, ok := g.installations[key]
	g.mu.Unlock()
	if ok {
		return id, nil
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := g.do(ctx, "GET", "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo)+"/installation", jwt, nil, &inst); err != nil {
		return 0, fmt.Errorf("is the app installed for %s/%s? %w", owner, repo, err)
	}
	g.mu.Lock()
	g.installations[key] = inst.ID
	g.mu.Unlock()
	return inst.ID, nil
}

type ghToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// mint returns an installation token for exactly these repositories of
// owner, with these permissions.
func (g *ghApp) mint(ctx context.Context, owner string, repos []string, perms map[string]string) (*ghToken, error) {
	if len(repos) == 0 {
		return nil, errors.New("no repositories")
	}
	jwt, err := g.jwt(time.Now())
	if err != nil {
		return nil, err
	}
	id, err := g.installation(ctx, jwt, owner, repos[0])
	if err != nil {
		return nil, err
	}
	var t ghToken
	err = g.do(ctx, "POST", "/app/installations/"+strconv.FormatInt(id, 10)+"/access_tokens", jwt,
		map[string]any{"repositories": repos, "permissions": perms}, &t)
	if err != nil {
		// A stale cached installation (app reinstalled) fails here.
		g.mu.Lock()
		delete(g.installations, strings.ToLower(owner))
		g.mu.Unlock()
		return nil, err
	}
	return &t, nil
}

// revoke revokes an installation token; one that already expired (401)
// counts as revoked.
func (g *ghApp) revoke(ctx context.Context, token string) error {
	err := g.do(ctx, "DELETE", "/installation/token", token, nil, nil)
	if err != nil && strings.Contains(err.Error(), ": 401 ") {
		return nil
	}
	return err
}

// revokeAll revokes tokens, returning the errors of those that failed.
func (g *ghApp) revokeAll(ctx context.Context, tokens []string) error {
	var errs []error
	for _, t := range tokens {
		if err := g.revoke(ctx, t); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// checkPerms validates a container's permissions against the configured
// maximum; empty means the maximum.
func (g *GitHubConfig) checkPerms(p map[string]string) (map[string]string, error) {
	if len(p) == 0 {
		return g.Permissions, nil
	}
	out := map[string]string{}
	for k, v := range p {
		if v == "" || v == "none" {
			continue
		}
		max, ok := g.Permissions[k]
		if !ok {
			return nil, fmt.Errorf("GitHub permission %s is not in github.permissions", k)
		}
		if permLevel(v) <= 0 || permLevel(v) > permLevel(max) {
			return nil, fmt.Errorf("GitHub permission %s: %q is more than %q or not a level", k, v, max)
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil, errors.New("no GitHub permissions selected")
	}
	return out, nil
}

func parsePerms(s string) (map[string]string, error) {
	if s == "" {
		return nil, nil
	}
	var p map[string]string
	return p, json.Unmarshal([]byte(s), &p)
}
