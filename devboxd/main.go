// devboxd: create and manage Incus containers provisioned with Nix and this
// repository's Home Manager configuration, logged into the tailnet, GitHub
// and Claude Code. It listens only on the host's tailnet addresses (the
// OS's tailscaled) and checks every request with WhoIs.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	configPath := flag.String("config", "/etc/devboxd/config.json", "configuration file")
	printUserData := flag.Bool("print-user-data", false, "print the cloud-init user-data a container gets, and exit")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	if *printUserData {
		ud, err := userData(cfg, "https://devboxd.example.ts.net", userDataOpts{SSH: cfg.Tailscale.SSH, GitHub: cfg.GitHub.AppID != ""})
		if err != nil {
			log.Fatal(err)
		}
		os.Stdout.WriteString(ud)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	lc := newLocalAPI(cfg.TailscaledSocket)
	st := waitForTailscale(ctx, lc)
	fqdn := strings.TrimSuffix(st.Self.DNSName, ".")

	tokens, err := openTokenStore(filepath.Join(cfg.StateDir, "github-tokens.json"))
	if err != nil {
		log.Fatal(err)
	}
	s := newService(cfg, lc, tokens)
	s.allowHost(strings.SplitN(fqdn, ".", 2)[0], fqdn)
	for _, ip := range st.TailscaleIPs {
		s.allowHost(ip)
	}
	if st.CurrentTailnet != nil {
		s.dnsSuffix = st.CurrentTailnet.MagicDNSSuffix
	}
	s.selfURL = "http://" + fqdn
	if cfg.HTTPS {
		s.selfURL = "https://" + fqdn
	}

	handler := s.routes()
	redirect := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+fqdn+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
	var servers []*http.Server
	serve := func(addr string, h http.Handler, tc *tls.Config) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatal(err)
		}
		if tc != nil {
			ln = tls.NewListener(ln, tc)
		}
		hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		go func() {
			if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Fatal(err)
			}
		}()
	}
	// Only the tailnet addresses: nothing else on the host's networks can
	// connect, and WhoIs knows every peer.
	for _, ip := range st.TailscaleIPs {
		if cfg.HTTPS {
			serve(net.JoinHostPort(ip, "443"), handler, &tls.Config{GetCertificate: lc.getCertificate(fqdn)})
			serve(net.JoinHostPort(ip, "80"), redirect, nil)
		} else {
			serve(net.JoinHostPort(ip, "80"), handler, nil)
		}
	}
	log.Printf("serving %s/ on %v", s.selfURL, st.TailscaleIPs)

	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		hs.Shutdown(sctx)
	}
}

// waitForTailscale waits for tailscaled to be up (it may start after us).
func waitForTailscale(ctx context.Context, lc *localAPI) *tsStatus {
	for {
		st, err := lc.status(ctx)
		if err == nil && st.BackendState == "Running" && len(st.TailscaleIPs) > 0 && st.Self.DNSName != "" {
			return st
		}
		if err != nil {
			log.Printf("waiting for tailscaled: %v", err)
		} else {
			log.Printf("waiting for tailscaled: %s", st.BackendState)
		}
		select {
		case <-ctx.Done():
			os.Exit(1)
		case <-time.After(5 * time.Second):
		}
	}
}
