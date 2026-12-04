package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"golang.org/x/oauth2/clientcredentials"
)

var tsAPI = "https://api.tailscale.com/api/v2"

var errNotFound = errors.New("not found")

// tsClient talks to the Tailscale API with an OAuth client.
type tsClient struct {
	cfg *TailscaleConfig
}

func (t *tsClient) http(ctx context.Context) (*http.Client, error) {
	secret, err := readSecret(t.cfg.OAuthClientSecretFile)
	if err != nil {
		return nil, err
	}
	cc := clientcredentials.Config{
		ClientID:     t.cfg.OAuthClientID,
		ClientSecret: secret,
		TokenURL:     tsAPI + "/oauth/token",
	}
	return cc.Client(ctx), nil
}

func (t *tsClient) do(ctx context.Context, method, path string, body, out any) error {
	hc, err := t.http(ctx)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, tsAPI+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("tailscale API %s %s: %w", method, path, errNotFound)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("tailscale API %s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type authKey struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

// createAuthKey makes a single-use, pre-authorized, tagged key that expires
// in an hour: long enough for cloud-init to get to `tailscale up`.
func (t *tsClient) createAuthKey(ctx context.Context, name string) (*authKey, error) {
	req := map[string]any{
		"capabilities": map[string]any{
			"devices": map[string]any{
				"create": map[string]any{
					"reusable":      false,
					"ephemeral":     false,
					"preauthorized": true,
					"tags":          t.cfg.Tags,
				},
			},
		},
		"expirySeconds": int((time.Hour).Seconds()),
		"description":   truncate("devboxd "+name, 50),
	}
	var k authKey
	if err := t.do(ctx, "POST", "/tailnet/-/keys", req, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

func (t *tsClient) revokeKey(ctx context.Context, id string) error {
	return t.do(ctx, "DELETE", "/tailnet/-/keys/"+url.PathEscape(id), nil, nil)
}

type tsDevice struct {
	ID       string   `json:"id"`
	NodeID   string   `json:"nodeId"`
	Hostname string   `json:"hostname"`
	Name     string   `json:"name"`
	Tags     []string `json:"tags"`
}

func (t *tsClient) ours(d tsDevice) bool {
	return slices.ContainsFunc(d.Tags, func(tag string) bool { return slices.Contains(t.cfg.Tags, tag) })
}

// deleteNode removes the container's registered node (its StableID, the
// API's nodeId), if it still exists and carries one of our tags.
func (t *tsClient) deleteNode(ctx context.Context, nodeID string) error {
	var d tsDevice
	err := t.do(ctx, "GET", "/device/"+url.PathEscape(nodeID), nil, &d)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !t.ours(d) {
		return fmt.Errorf("tailnet device %s (%s) doesn't have one of the tags %v; not deleting it", nodeID, d.Name, t.cfg.Tags)
	}
	err = t.do(ctx, "DELETE", "/device/"+url.PathEscape(nodeID), nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// deleteDevicesByHostname is the fallback for a container that never
// registered its node: the tailnet devices with this OS hostname that carry
// one of our tags, so a personal device that happens to share the name is
// never touched.
func (t *tsClient) deleteDevicesByHostname(ctx context.Context, hostname string) error {
	var res struct {
		Devices []tsDevice `json:"devices"`
	}
	if err := t.do(ctx, "GET", "/tailnet/-/devices", nil, &res); err != nil {
		return err
	}
	for _, d := range res.Devices {
		if d.Hostname != hostname || !t.ours(d) {
			continue
		}
		if err := t.do(ctx, "DELETE", "/device/"+url.PathEscape(d.ID), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
