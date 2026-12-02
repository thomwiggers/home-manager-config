// devboxd: create Incus containers provisioned with Nix and this
// repository's Home Manager configuration, logged into the tailnet, GitHub
// and Claude Code. Served only on the tailnet (tsnet); every request is
// checked with WhoIs against allowed_users.
package main

import (
	"context"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tailscale.com/tsnet"
)

func main() {
	configPath := flag.String("config", "/etc/devboxd/config.json", "configuration file")
	printUserData := flag.Bool("print-user-data", false, "print the cloud-init user-data and exit")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	if *printUserData {
		ud, err := userData(cfg, "https://"+cfg.Hostname+".example.ts.net")
		if err != nil {
			log.Fatal(err)
		}
		os.Stdout.WriteString(ud)
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ts := &tsnet.Server{
		Hostname: cfg.Hostname,
		Dir:      cfg.StateDir,
		UserLogf: log.Printf,
	}
	// Without state, tsnet joins with TS_AUTHKEY, or else with the OAuth
	// client (which then needs tags for this node).
	if os.Getenv("TS_AUTHKEY") == "" && len(cfg.Tailscale.ServiceTags) > 0 {
		if ts.ClientSecret, err = readSecret(cfg.Tailscale.OAuthClientSecretFile); err != nil {
			log.Fatal(err)
		}
		ts.AdvertiseTags = cfg.Tailscale.ServiceTags
	}
	defer ts.Close()
	st, err := ts.Up(ctx)
	if err != nil {
		log.Fatal(err)
	}
	lc, err := ts.LocalClient()
	if err != nil {
		log.Fatal(err)
	}

	s := newService(cfg, lc)
	fqdn := strings.TrimSuffix(st.Self.DNSName, ".")
	s.allowHost(strings.SplitN(fqdn, ".", 2)[0], fqdn)
	for _, ip := range st.TailscaleIPs {
		s.allowHost(ip.String())
	}
	if st.CurrentTailnet != nil {
		s.dnsSuffix = st.CurrentTailnet.MagicDNSSuffix
	}

	s.selfURL = "http://" + fqdn
	if cfg.HTTPS {
		s.selfURL = "https://" + fqdn
	}
	handler := s.routes()
	var servers []*http.Server
	serve := func(ln net.Listener, h http.Handler) {
		hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, hs)
		go func() {
			if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Fatal(err)
			}
		}()
	}
	ln80, err := ts.Listen("tcp", ":80")
	if err != nil {
		log.Fatal(err)
	}
	if cfg.HTTPS {
		ln443, err := ts.ListenTLS("tcp", ":443")
		if err != nil {
			log.Fatal(err)
		}
		serve(ln443, handler)
		serve(ln80, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+fqdn+r.URL.RequestURI(), http.StatusMovedPermanently)
		}))
		log.Printf("serving https://%s/", fqdn)
	} else {
		serve(ln80, handler)
		log.Printf("serving http://%s/", fqdn)
	}

	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		hs.Shutdown(sctx)
	}
}
