// email-api: HTTP + MCP gateway for sending mail from nathanblatter.com
// through the house postfix relay, with on-disk spooling and iMessage paging
// when the relay is down.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nathanblatter/email-api/internal/api"
	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/bridge"
	"github.com/nathanblatter/email-api/internal/config"
	"github.com/nathanblatter/email-api/internal/connector"
	"github.com/nathanblatter/email-api/internal/fallback"
	"github.com/nathanblatter/email-api/internal/files"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/imapd"
	"github.com/nathanblatter/email-api/internal/inbox"
	"github.com/nathanblatter/email-api/internal/ledger"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mcpserver"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
)

var Version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "-version" {
		fmt.Println(Version)
		return
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(log)

	// The SQS bridge is its own process (compose service `bridge`) with its
	// own, smaller env; it must not require the server's EMAIL_API_KEY etc.
	if len(os.Args) > 1 && os.Args[1] == "sqs-bridge" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		code := bridge.Main(ctx, log, bridge.ConfigFromEnv())
		stop()
		os.Exit(code)
	}
	// The IMAP/SMTP mail gateway for Apple Mail (compose service `mailgw`).
	if len(os.Args) > 1 && os.Args[1] == "mail-gateway" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		code := imapd.Main(ctx, log, imapd.ConfigFromEnv())
		stop()
		os.Exit(code)
	}
	// Likewise the SES inbound bridge (compose service `inbound`).
	if len(os.Args) > 1 && os.Args[1] == "ses-inbound" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		code := bridge.InboundMain(ctx, log, bridge.InboundConfigFromEnv())
		stop()
		os.Exit(code)
	}

	cfg, err := config.FromEnv()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 {
		os.Exit(keysCLI(cfg, os.Args[1:]))
	}
	sp, err := spool.Open(cfg.SpoolDir)
	if err != nil {
		log.Error("spool", "err", err)
		os.Exit(1)
	}

	var sender mail.Sender = &mail.SMTPSender{Addr: cfg.SMTPAddr(), Log: log}
	if len(cfg.SESDomains) > 0 {
		ses, err := mail.OpenSES(context.Background(), cfg.SESRegion)
		if err != nil {
			log.Error("ses", "err", err)
			os.Exit(1)
		}
		routes := make(map[string]mail.Sender, len(cfg.SESDomains))
		for _, d := range cfg.SESDomains {
			routes[d] = ses
		}
		sender = mail.NewRoutedSender(sender, routes)
	}
	var pager fallback.Pager
	im := &fallback.IMessage{URL: cfg.IMessageURL, APIKey: cfg.IMessageKey, Recipient: cfg.IMessageRecipient}
	if im.Configured() {
		pager = im
	} else {
		log.Warn("iMessage fallback not configured; outages will only be logged")
	}
	q := quota.New(cfg.DailyBudget, cfg.RedisURL)

	var store files.Store = files.Nop{}
	if cfg.FilesEnabled() {
		m, err := files.New(files.Config{Endpoint: cfg.MinIOEndpoint, AccessKey: cfg.MinIOAccessKey, SecretKey: cfg.MinIOSecretKey,
			Secure: cfg.MinIOSecure, Bucket: cfg.FilesBucket, PublicURL: cfg.FilesPublicURL, TTL: cfg.FilesTTL})
		if err != nil {
			log.Error("files store", "err", err)
			os.Exit(1)
		}
		initCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if err := m.Init(initCtx); err != nil {
			// Not fatal: mail still sends; oversized attachments are rejected until MinIO is back.
			log.Error("files store init failed; download links disabled until restart", "err", err)
		} else {
			store = m
		}
		cancel()
	} else {
		log.Warn("download links not configured (MINIO_* / EMAIL_FILES_PUBLIC_URL); attachments over the limit will be rejected")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // a second signal ends the process at once

	var in *inbox.Service
	var pg *inbox.PG
	var keys auth.Keys = auth.NewStatic(cfg.APIKey)
	var sendKeys *idempotency.Store // nil without a database: keys are then not honoured
	var led *ledger.Ledger          // likewise: nothing is recorded
	if cfg.InboxEnabled() {
		initCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var err error
		pg, err = inbox.OpenPG(initCtx, inbox.PGConfig{DatabaseURL: cfg.DatabaseURL, MinIOEndpoint: cfg.MinIOEndpoint,
			MinIOAccessKey: cfg.MinIOAccessKey, MinIOSecretKey: cfg.MinIOSecretKey, MinIOSecure: cfg.MinIOSecure, Bucket: cfg.InboxBucket})
		cancel()
		if err != nil {
			// Receiving is a hard dependency once configured: a silent inbox is
			// worse than a loud restart loop.
			log.Error("inbox store", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		kctx, kcancel := context.WithTimeout(context.Background(), 10*time.Second)
		pk, err := auth.OpenPG(kctx, pg.Pool(), cfg.APIKey)
		kcancel()
		if err != nil {
			log.Error("api keys", "err", err)
			os.Exit(1)
		}
		keys = pk
		ictx, icancel := context.WithTimeout(context.Background(), 10*time.Second)
		sendKeys, err = idempotency.Open(ictx, pg.Pool())
		icancel()
		if err != nil {
			log.Error("idempotency keys", "err", err)
			os.Exit(1)
		}
		lctx, lcancel := context.WithTimeout(context.Background(), 10*time.Second)
		led, err = ledger.Open(lctx, pg.Pool(), log)
		lcancel()
		if err != nil {
			log.Error("ledger", "err", err)
			os.Exit(1)
		}
		go purgeLoop(ctx, log, "idempotency keys", sendKeys.Purge)
		go purgeLoop(ctx, log, "ledger rows", led.Purge)
		in = &inbox.Service{Store: pg, Secret: cfg.InboundSecret, Pager: pager, Notify: cfg.InboxNotify, Ledger: led, Log: log}
	} else {
		log.Warn("inbox not configured (EMAIL_INBOUND_SECRET / DATABASE_URL / MINIO_*); receiving disabled")
	}

	svc := service.New(sender, pager, sp, q, store, log, service.Options{
		Policy:       mail.Policy{DefaultFrom: cfg.DefaultFrom, AllowedDomains: cfg.AllowedFromDomains, MaxBytes: cfg.MaxMessageBytes},
		MaxLinkBytes: cfg.MaxUploadBytes,
		SpoolMaxAge:  cfg.SpoolMaxAge,
		PageInterval: cfg.PageInterval,
		// The budget exists for the Brevo relay; SES-routed domains have their own limits.
		UnmeteredDomains: cfg.SESDomains,
		Keys:             sendKeys,
		Ledger:           led,
	})
	retries := make(chan struct{})
	go func() {
		defer close(retries)
		svc.RunRetries(ctx, cfg.RetryInterval)
	}()

	mcpHandler := endStreams(ctx, mcpserver.NewHandler(svc, in, Version))
	var handler http.Handler = api.New(svc, keys, cfg.MaxUploadBytes, log, mcpHandler, in)

	// Public connector (phone / claude.ai): Squawk-verified bearer-only /mcp
	// plus its protected-resource metadata on the public hostname; everything
	// else stays Tailscale-only. Enforced in-app by Host, so a misconfigured
	// tunnel cannot widen exposure.
	if cfg.PublicURL != "" {
		ccfg := connector.Config{PublicURL: cfg.PublicURL, Issuer: cfg.AuthIssuer, ServiceID: cfg.AuthServiceID, MaxUploadBytes: cfg.MaxUploadBytes}
		if setup := mailSetup(cfg, pg, log); setup != nil {
			ccfg.Mail = setup
			log.Info("apple mail setup page enabled", "path", "/mail")
		}
		pub, host, err := connector.Handler(ccfg, mcpHandler)
		if err != nil {
			log.Error("public connector", "err", err)
			os.Exit(1)
		}
		handler = connector.SplitByHost(host, pub, handler)
		log.Info("public connector enabled (Squawk tokens, bearer /mcp only)", "host", host, "issuer", cfg.AuthIssuer)
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	pub := &http.Server{Addr: cfg.FilesAddr, Handler: api.Files(store, in, log), ReadHeaderTimeout: 10 * time.Second}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
	pubLn, err := net.Listen("tcp", cfg.FilesAddr)
	if err != nil {
		log.Error("files server", "err", err)
		os.Exit(1)
	}

	log.Info("email-api listening", "addr", cfg.Addr, "version", Version, "relay", cfg.SMTPAddr(),
		"default_from", cfg.DefaultFrom, "allowed_domains", cfg.AllowedFromDomains,
		"daily_budget", cfg.DailyBudget, "quota", q.Backend(), "spool", cfg.SpoolDir, "imessage_fallback", pager != nil,
		"files", store.Configured(), "files_addr", cfg.FilesAddr, "files_url", cfg.FilesPublicURL, "inbox", in != nil)
	if err := serve(ctx, log, drainLimit, retries, endpoint{"api", srv, ln}, endpoint{"files", pub, pubLn}); err != nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}

// purgeLoop deletes expired rows now and then every hour until ctx ends.
func purgeLoop(ctx context.Context, log *slog.Logger, what string, purge func(context.Context) (int64, error)) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if n, err := purge(pctx); err != nil && ctx.Err() == nil {
			log.Error("cleanup failed", "of", what, "err", err)
		} else if n > 0 {
			log.Info("expired rows removed", "of", what, "count", n)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
