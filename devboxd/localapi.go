package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// A minimal client for tailscaled's LocalAPI (HTTP over its Unix socket),
// so devboxd works with the OS's tailscaled and needs no tailscale.com Go
// module (and none of its Go toolchain requirements). whois and status
// need only read access; cert needs operator rights or TS_PERMIT_CERT_UID.

type whoIsResponse struct {
	Node struct {
		StableID string   `json:"StableID"`
		Name     string   `json:"Name"`
		Tags     []string `json:"Tags"`
	} `json:"Node"`
	UserProfile struct {
		LoginName string `json:"LoginName"`
	} `json:"UserProfile"`
}

func (w *whoIsResponse) tagged() bool { return len(w.Node.Tags) > 0 }

type tsStatus struct {
	BackendState string   `json:"BackendState"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Self         struct {
		DNSName string `json:"DNSName"`
	} `json:"Self"`
	CurrentTailnet *struct {
		MagicDNSSuffix string `json:"MagicDNSSuffix"`
	} `json:"CurrentTailnet"`
}

type localAPI struct {
	hc *http.Client

	mu        sync.Mutex
	cert      *tls.Certificate
	certFetch time.Time
}

func newLocalAPI(socket string) *localAPI {
	return &localAPI{hc: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}}
}

func (l *localAPI) get(ctx context.Context, path string) ([]byte, error) {
	// The host name must be local-tailscaled.sock.
	req, err := http.NewRequestWithContext(ctx, "GET", "http://local-tailscaled.sock/localapi/v0/"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tailscaled %s: %s: %s", path, resp.Status, bytes.TrimSpace(b))
	}
	return b, nil
}

func (l *localAPI) WhoIs(ctx context.Context, remoteAddr string) (*whoIsResponse, error) {
	b, err := l.get(ctx, "whois?addr="+url.QueryEscape(remoteAddr))
	if err != nil {
		return nil, err
	}
	var w whoIsResponse
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, err
	}
	if w.Node.StableID == "" {
		return nil, fmt.Errorf("whois %s: no node", remoteAddr)
	}
	return &w, nil
}

func (l *localAPI) status(ctx context.Context) (*tsStatus, error) {
	b, err := l.get(ctx, "status?peers=false")
	if err != nil {
		return nil, err
	}
	var st tsStatus
	return &st, json.Unmarshal(b, &st)
}

// getCertificate serves the node's own certificate, refetched twice a day
// (tailscaled renews it).
func (l *localAPI) getCertificate(domain string) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.cert != nil && time.Since(l.certFetch) < 12*time.Hour {
			return l.cert, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		b, err := l.get(ctx, "cert/"+url.PathEscape(domain)+"?type=pair")
		if err != nil {
			if l.cert != nil {
				return l.cert, nil
			}
			return nil, err
		}
		// The key PEM block comes first, then the certificate chain;
		// X509KeyPair finds each by block type.
		c, err := tls.X509KeyPair(b, b)
		if err != nil {
			return nil, err
		}
		l.cert, l.certFetch = &c, time.Now()
		return l.cert, nil
	}
}
