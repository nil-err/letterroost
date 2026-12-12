package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strings"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/clientapi"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/httpapi"
	"github.com/nil-err/letterroost/internal/storage"
)

func labAddress(addr string) (netip.AddrPort, error) {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" {
		return netip.AddrPort{}, errors.New("--client-lab requires a literal loopback IP and numeric port")
	}
	return ap, nil
}

func serveClientLab(ctx context.Context, opts serveOptions, stdout io.Writer, onReady func(string), sessions *auth.SessionManager, limiter *auth.LoginLimiter, cfg httpapi.Config) error {
	ap, err := labAddress(opts.ListenAddr)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(opts.DataDir, "client-lab.crt"), filepath.Join(opts.DataDir, "client-lab.key"))
	if err != nil {
		return err
	}
	ln, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(ap))
	if err != nil {
		return err
	}
	defer ln.Close()
	host := ln.Addr().String()
	if _, err := labAddress(host); err != nil {
		return err
	}
	files, err := storage.NewManager(opts.DataDir)
	if err != nil {
		return err
	}
	defer files.Close()
	store, err := db.Open(ctx, filepath.Join(files.DataDir(), "db", "mailhub.sqlite"))
	if err != nil {
		return err
	}
	defer store.Close()
	accounts, err := db.ListAccounts(ctx, store.DB())
	if err != nil {
		return err
	}
	if len(accounts) != 1 || accounts[0].ID != "lab" || accounts[0].Email != "lab@example.invalid" || accounts[0].Sensitivity != db.SensitivityPersonal || accounts[0].IMAPHost != "" || accounts[0].SMTPHost != "" {
		return errors.New("--client-lab requires the isolated synthetic mailbox")
	}
	cfg.ClientV1 = &clientapi.Config{
		Instance: "LetterRoost loopback", ClientID: "lab", ClientName: "Synthetic client",
		RedirectURI: "https://" + host + "/callback", Accounts: []string{"lab"},
	}
	api, err := httpapi.NewServer(store, files, nil, archive.NewEngine(store, files), nil, nil, sessions, limiter, cfg)
	if err != nil {
		return err
	}
	secure := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	return serveHTTP(ctx, secure, "https", labHandler(host, api), cfg.Logger, stdout, onReady, nil)
}

func labHandler(host string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := labAddress(r.RemoteAddr); err != nil || r.Host != host || r.TLS == nil {
			http.Error(w, "loopback only", http.StatusForbidden)
			return
		}
		for key := range r.Header {
			if key == "Forwarded" || key == "X-Real-Ip" || strings.HasPrefix(key, "X-Forwarded-") {
				http.Error(w, "no proxy", http.StatusForbidden)
				return
			}
		}
		// Never expose provider OAuth, SMTP, webhooks, MCP or SPA fallbacks.
		switch r.URL.Path {
		case "/source.tar.gz", "/health", "/api/auth/login", "/api/auth/logout", "/api/auth/me":
		default:
			if !clientapi.Matches(r.URL.Path) {
				http.NotFound(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
