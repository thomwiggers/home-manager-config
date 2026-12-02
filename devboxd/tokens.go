package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// tokenStore records the GitHub tokens devboxd has handed to each
// container, so they can be revoked when the container is deleted or its
// access changes, even across a restart of devboxd. A container keeps its
// two newest tokens (it refreshes every 20 minutes and a git operation may
// still be using the previous one); older ones are revoked. Persisted as
// JSON, 0600, in state_dir.
type tokenStore struct {
	path string

	mu      sync.Mutex
	tokens  map[string][]issuedToken // host/name
	blocked map[string]bool          // being deleted or changed: issue nothing
}

type issuedToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

const keepTokens = 2

func openTokenStore(path string) (*tokenStore, error) {
	s := &tokenStore{path: path, tokens: map[string][]issuedToken{}, blocked: map[string]bool{}}
	if path == "" {
		return s, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(b, &s.tokens)
}

// save writes the store; called with mu held.
func (s *tokenStore) save() error {
	if s.path == "" {
		return nil
	}
	now := time.Now()
	for k, l := range s.tokens {
		l = live(l, now)
		if len(l) == 0 {
			delete(s.tokens, k)
		} else {
			s.tokens[k] = l
		}
	}
	b, err := json.MarshalIndent(s.tokens, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".tokens-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

func live(l []issuedToken, now time.Time) []issuedToken {
	var out []issuedToken
	for _, t := range l {
		if t.ExpiresAt.After(now) {
			out = append(out, t)
		}
	}
	return out
}

// add records a token just issued to key. It returns the tokens to revoke:
// older ones beyond keepTokens or, if key is blocked, the new one itself
// (then ok is false and the token must not be handed out).
func (s *tokenStore) add(key string, t issuedToken) (revoke []string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocked[key] {
		return []string{t.Token}, false, nil
	}
	l := append(live(s.tokens[key], time.Now()), t)
	sort.Slice(l, func(i, j int) bool { return l[i].ExpiresAt.Before(l[j].ExpiresAt) })
	for len(l) > keepTokens {
		revoke = append(revoke, l[0].Token)
		l = l[1:]
	}
	s.tokens[key] = l
	return revoke, true, s.save()
}

// block stops new tokens for key and returns (and forgets) the live ones,
// for the caller to revoke.
func (s *tokenStore) block(key string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocked[key] = true
	var out []string
	for _, t := range live(s.tokens[key], time.Now()) {
		out = append(out, t.Token)
	}
	delete(s.tokens, key)
	return out, s.save()
}

func (s *tokenStore) unblock(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blocked, key)
}

func (s *tokenStore) isBlocked(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocked[key]
}

// count reports how many live tokens key holds.
func (s *tokenStore) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(live(s.tokens[key], time.Now()))
}
