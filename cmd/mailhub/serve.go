package main

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/auth"
	"github.com/nil-err/letterroost/internal/crypto"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/httpapi"
	"github.com/nil-err/letterroost/internal/imapsync"
	"github.com/nil-err/letterroost/internal/mcp"
	"github.com/nil-err/letterroost/internal/oauth"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
	"github.com/nil-err/letterroost/internal/webhook"
	"github.com/nil-err/letterroost/web"
)

func runHashPassword(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hash-password", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var password string
	fs.StringVar(&password, "password", "", "Plaintext password to hash (prefer stdin pipe in production)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if password == "" {
		if stdin == nil {
			stdin = os.Stdin
		}
		reader := bufio.NewReader(stdin)
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			fmt.Fprintf(stderr, "read password from stdin failed: %v\n", err)
			return 1
		}
		password = strings.TrimRight(line, "\r\n")
	}
	if password == "" {
		fmt.Fprintln(stderr, "error: password must not be empty (pass via stdin or --password)")
		return 2
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		fmt.Fprintf(stderr, "hash-password failed: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, hash)
	return 0
}

type serveOptions struct {
	ListenAddr                   string
	DataDir                      string
	MasterKey                    string
	AdminUser                    string
	AdminPasswordHash            string
	SessionSecret                string
	AdminTOTPSecret              string
	PublicBaseURL                string
	TrustedProxies               string
	GoogleClientID               string
	GoogleClientSecret           string
	MicrosoftClientID            string
	MicrosoftClientSecret        string
	SyncPollInterval             time.Duration
	WALCheckpointInterval        time.Duration
	DisableSync                  bool
	ClientLab                    bool
	PersonalAccount, PersonalDir string
	PersonalSend                 bool
	WebhookAllowPrivate          bool
}

const defaultWALCheckpointInterval = 6 * time.Hour

func loadServeOptionsFromEnv() serveOptions {
	poll := imapsync.DefaultPollInterval
	if raw := strings.TrimSpace(os.Getenv("MAILHUB_SYNC_POLL_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			poll = d
		}
	}
	walInterval := defaultWALCheckpointInterval
	if raw := strings.TrimSpace(os.Getenv("MAILHUB_WAL_CHECKPOINT_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			walInterval = d
		}
	}
	listen := strings.TrimSpace(os.Getenv("MAILHUB_LISTEN_ADDR"))
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	adminUser := strings.TrimSpace(os.Getenv("MAILHUB_ADMIN_USER"))
	if adminUser == "" {
		adminUser = "admin"
	}
	disableSync := strings.EqualFold(strings.TrimSpace(os.Getenv("MAILHUB_DISABLE_SYNC")), "true") ||
		strings.TrimSpace(os.Getenv("MAILHUB_DISABLE_SYNC")) == "1"
	webhookAllowPrivate := false
	if raw := strings.TrimSpace(os.Getenv("MAILHUB_WEBHOOK_ALLOW_PRIVATE")); raw != "" {
		webhookAllowPrivate = strings.EqualFold(raw, "true") || raw == "1"
	}

	return serveOptions{
		ListenAddr:            listen,
		DataDir:               strings.TrimSpace(os.Getenv("MAILHUB_DATA_DIR")),
		MasterKey:             strings.TrimSpace(os.Getenv("MAILHUB_MASTER_KEY")),
		AdminUser:             adminUser,
		AdminPasswordHash:     strings.TrimSpace(os.Getenv("MAILHUB_ADMIN_PASSWORD_HASH")),
		SessionSecret:         strings.TrimSpace(os.Getenv("MAILHUB_SESSION_SECRET")),
		AdminTOTPSecret:       strings.TrimSpace(os.Getenv("MAILHUB_ADMIN_TOTP_SECRET")),
		PublicBaseURL:         strings.TrimSpace(os.Getenv("MAILHUB_PUBLIC_BASE_URL")),
		TrustedProxies:        strings.TrimSpace(os.Getenv("MAILHUB_TRUSTED_PROXIES")),
		GoogleClientID:        strings.TrimSpace(os.Getenv("MAILHUB_GOOGLE_CLIENT_ID")),
		GoogleClientSecret:    strings.TrimSpace(os.Getenv("MAILHUB_GOOGLE_CLIENT_SECRET")),
		MicrosoftClientID:     strings.TrimSpace(os.Getenv("MAILHUB_MICROSOFT_CLIENT_ID")),
		MicrosoftClientSecret: strings.TrimSpace(os.Getenv("MAILHUB_MICROSOFT_CLIENT_SECRET")),
		SyncPollInterval:      poll,
		WALCheckpointInterval: walInterval,
		DisableSync:           disableSync,
		WebhookAllowPrivate:   webhookAllowPrivate,
	}
}

func runServe(args []string, stdout, stderr io.Writer) int {
	opts := loadServeOptionsFromEnv()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.ListenAddr, "listen", opts.ListenAddr, "HTTP listen address (env MAILHUB_LISTEN_ADDR)")
	fs.StringVar(&opts.DataDir, "data-dir", opts.DataDir, "Path to LetterRoost data directory (env MAILHUB_DATA_DIR)")
	fs.DurationVar(&opts.SyncPollInterval, "poll-interval", opts.SyncPollInterval, "IMAP fallback poll interval (env MAILHUB_SYNC_POLL_INTERVAL)")
	fs.StringVar(&opts.PersonalAccount, "client-personal", "", "Isolated iOS pilot for one personal Gmail account ID (read-only by default)")
	fs.StringVar(&opts.PersonalDir, "client-state", "", "Private pilot state directory outside data-dir, with client.crt and client.key")
	fs.BoolVar(&opts.PersonalSend, "client-self-send", false, "Permit individually Web-approved Gmail delivery to self in the personal pilot")
	fs.BoolVar(&opts.ClientLab, "client-lab", false, "Serve only the synthetic client lab on loopback HTTPS (requires client-lab.crt and client-lab.key in data-dir)")
	fs.BoolVar(&opts.DisableSync, "disable-sync", opts.DisableSync, "Disable background IMAP sync loops (env MAILHUB_DISABLE_SYNC)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	// A positional argument or -- can hide all following pilot flags from Visit.
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "serve does not accept positional arguments")
		return 2
	}

	// An empty pilot option must not accidentally start ordinary workers.
	pilotFlag := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "client-personal" || f.Name == "client-state" || f.Name == "client-self-send" {
			pilotFlag = true
		}
	})
	if pilotFlag && (opts.PersonalAccount == "" || opts.PersonalDir == "" || opts.ClientLab) {
		fmt.Fprintln(stderr, "personal pilot requires --client-personal and --client-state without --client-lab")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serveWithContext(ctx, opts, stdout, stderr, nil); err != nil {
		fmt.Fprintf(stderr, "mailhub serve failed: %v\n", err)
		return 1
	}
	return 0
}

func serveWithContext(ctx context.Context, opts serveOptions, stdout, stderr io.Writer, onReady func(addr string)) error {
	if opts.DataDir == "" {
		return errors.New("MAILHUB_DATA_DIR (or --data-dir) is required")
	}
	if opts.MasterKey == "" {
		return errors.New("MAILHUB_MASTER_KEY is required")
	}
	if opts.AdminPasswordHash == "" {
		return errors.New("MAILHUB_ADMIN_PASSWORD_HASH is required (generate with 'mailhub hash-password')")
	}

	masterKeyBytes, err := crypto.ParseKey(opts.MasterKey)
	if err != nil {
		return fmt.Errorf("invalid MAILHUB_MASTER_KEY: %w", err)
	}
	cipher, err := crypto.New(masterKeyBytes)
	if err != nil {
		return fmt.Errorf("init cipher: %w", err)
	}

	if opts.AdminTOTPSecret != "" {
		if _, err := auth.DecodeTOTPSecret(opts.AdminTOTPSecret); err != nil {
			return fmt.Errorf("invalid MAILHUB_ADMIN_TOTP_SECRET: %w", err)
		}
	}

	var sessionSecret []byte
	if opts.SessionSecret != "" {
		sessionSecret = []byte(opts.SessionSecret)
	} else {
		// Derive domain-separated 32-byte signing secret when MAILHUB_SESSION_SECRET is not explicitly provided.
		mac := hmac.New(sha256.New, masterKeyBytes)
		mac.Write([]byte("mailhub-derived-session-secret-v1"))
		sessionSecret = mac.Sum(nil)
	}

	trustedProxies, err := auth.ParseTrustedProxies(opts.TrustedProxies)
	if err != nil {
		return fmt.Errorf("invalid MAILHUB_TRUSTED_PROXIES: %w", err)
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logger.Info("security policy initialized",
		"webhook_allow_private", opts.WebhookAllowPrivate,
		"trusted_proxy_cidrs", len(trustedProxies),
	)

	sessions, err := auth.NewSessionManager(sessionSecret, auth.WithTrustedProxies(trustedProxies))
	if err != nil {
		return fmt.Errorf("init session manager: %w", err)
	}
	limiter := auth.NewLoginLimiter(auth.DefaultMaxLoginFailures, auth.DefaultLoginWindow, nil)
	cfg := httpapi.Config{
		AdminUser: opts.AdminUser, AdminPasswordHash: opts.AdminPasswordHash,
		AdminTOTPSecret: opts.AdminTOTPSecret, TrustedProxies: trustedProxies, Logger: logger,
	}
	distFS, err := web.DistFS()
	if err != nil {
		return fmt.Errorf("load embedded web assets: %w", err)
	}

	cfg.StaticFS = distFS
	// Branch before opening the regular data directory or starting any workers.
	if opts.PersonalAccount != "" || opts.PersonalDir != "" || opts.PersonalSend {
		return servePersonal(ctx, opts, stdout, onReady, cipher, sessionSecret, limiter, cfg)
	}
	if opts.ClientLab {
		return serveClientLab(ctx, opts, stdout, onReady, sessions, limiter, cfg)
	}

	storageMgr, err := storage.NewManager(opts.DataDir)
	if err != nil {
		return fmt.Errorf("init storage: %w", err)
	}
	defer storageMgr.Close()

	store, err := db.Open(ctx, filepath.Join(storageMgr.DataDir(), "db", "mailhub.sqlite"))
	if err != nil {
		return fmt.Errorf("open sqlite store: %w", err)
	}
	defer store.Close()

	walStopCh := make(chan struct{})
	walDoneCh := make(chan struct{})
	walInterval := opts.WALCheckpointInterval
	if walInterval <= 0 {
		walInterval = defaultWALCheckpointInterval
	}
	go func() {
		defer close(walDoneCh)
		ticker := time.NewTicker(walInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-walStopCh:
				return
			case <-ticker.C:
				res, cerr := store.CheckpointTruncate(ctx)
				if cerr != nil {
					if !errors.Is(cerr, context.Canceled) {
						logger.Warn("periodic sqlite wal checkpoint failed", "error_type", fmt.Sprintf("%T", cerr))
					}
					continue
				}
				logger.Info("periodic sqlite wal checkpoint completed",
					"busy", res.Busy,
					"log_frames", res.LogFrames,
					"checkpointed_frames", res.CheckpointedFrames,
				)
			}
		}
	}()
	defer func() {
		close(walStopCh)
		<-walDoneCh
	}()

	// Ensure default Collect folder exists on first start.
	if _, err := db.EnsureFolder(ctx, store.DB(), "Collect", db.FolderKindCollection); err != nil {
		return fmt.Errorf("ensure default Collect folder: %w", err)
	}

	oauthMgr := oauth.NewManager(store, cipher, oauth.Config{
		PublicBaseURL: opts.PublicBaseURL,
		Google: oauth.ProviderConfig{
			ClientID:     opts.GoogleClientID,
			ClientSecret: opts.GoogleClientSecret,
		},
		Microsoft: oauth.ProviderConfig{
			ClientID:     opts.MicrosoftClientID,
			ClientSecret: opts.MicrosoftClientSecret,
		},
	})

	webhookAllowPrivate := opts.WebhookAllowPrivate
	webhookWorker := webhook.NewWorker(store, cipher, webhook.Config{
		PublicBaseURL:        opts.PublicBaseURL,
		AllowPrivateNetworks: &webhookAllowPrivate,
		Logger:               logger,
	})
	webhookWorker.Start(ctx)
	defer webhookWorker.Stop()

	dialer := imapsync.NewGoIMAPDialer()
	dialer.TempDir = filepath.Join(storageMgr.DataDir(), "tmp")
	resolver := imapsync.NewCredentialResolver(cipher, oauthMgr)
	cleaner := imapsync.NewRemoteCleaner(dialer, resolver, imapsync.WithMessageDB(store.DB()))
	engine := archive.NewEngine(store, storageMgr,
		archive.WithRemoteCleaner(cleaner),
		archive.WithWebhookTrigger(webhookWorker.Trigger),
	)

	syncMgr := imapsync.NewManager(store, engine, dialer, resolver, imapsync.ManagerConfig{
		PollInterval: opts.SyncPollInterval,
		Logger:       logger,
	})
	if !opts.DisableSync {
		if err := syncMgr.Start(ctx); err != nil {
			return fmt.Errorf("start imap sync manager: %w", err)
		}
		defer syncMgr.Stop()
	}

	smtpDialer := smtpsend.NewGoSMTPDialer()
	smtpResolver := smtpsend.NewCredentialResolver(cipher, oauthMgr)
	smtpSvc := smtpsend.NewService(store, storageMgr, engine, smtpDialer, smtpResolver,
		smtpsend.WithLogger(logger),
		smtpsend.WithSentAppender(syncMgr),
	)

	mcpSrv := mcp.NewServer(store, storageMgr, engine, smtpSvc, syncMgr, mcp.Config{
		PublicBaseURL: opts.PublicBaseURL,
		Logger:        logger,
	})

	cfg.PublicBaseURL = opts.PublicBaseURL
	cfg.Sender = smtpSvc
	cfg.WebhookWorker = webhookWorker
	cfg.MCPServer = mcpSrv
	apiServer, err := httpapi.NewServer(store, storageMgr, cipher, engine, oauthMgr, syncMgr, sessions, limiter, cfg)
	if err != nil {
		return fmt.Errorf("init http api server: %w", err)
	}

	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", opts.ListenAddr, err)
	}

	return serveHTTP(ctx, ln, "http", apiServer.Handler(), logger, stdout, onReady, func() {
		smtpSvc.WaitBackground()
		webhookWorker.Stop()
	})
}

func serveHTTP(ctx context.Context, ln net.Listener, scheme string, handler http.Handler, logger *slog.Logger, stdout io.Writer, onReady func(string), drained func()) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	fmt.Fprintf(stdout, "LetterRoost serving on %s://%s\n", scheme, ln.Addr().String())
	if onReady != nil {
		onReady(ln.Addr().String())
	}

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down LetterRoost gracefully")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http server shutdown: %w", err)
		}
		<-errCh
		if drained != nil {
			drained()
		}
		return nil
	}
}
