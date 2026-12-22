// Package config loads the service configuration from environment variables.
// The surface is deliberately a flat .env: every knob is one variable with a
// sensible default, so the compose file and .env.example are the whole story.
package config

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxUploadMB is the request-body cap and the largest single linked
// file when EMAIL_MAX_UPLOAD_MB is not set.
const DefaultMaxUploadMB = 100

type Config struct {
	Addr   string // listen address, e.g. ":4500"
	APIKey string // X-API-Key for /send, /send/batch, /queue, /mcp

	SMTPHost string
	SMTPPort int

	DefaultFrom        string   // used when a request omits "from"
	AllowedFromDomains []string // From must be under one of these domains (SESDomains are added)

	// SES: From domains routed through the Amazon SES API instead of the
	// postfix relay (byuisresearch.com, whose DNS/DKIM live in AWS). Empty →
	// everything goes to postfix. Credentials come from the SDK chain
	// (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY in the environment).
	SESDomains []string
	SESRegion  string

	// Daily send budget (recipients counted, matching how the relay counts).
	// Over budget, mail is spooled until the next UTC day instead of being
	// bounced by the relay.
	DailyBudget int
	RedisURL    string // counter store; empty or unreachable → in-memory fallback

	// Fallback paging via the iMessage API when the relay is down.
	IMessageURL       string
	IMessageKey       string
	IMessageRecipient string
	PageInterval      time.Duration // minimum gap between outage pages

	SpoolDir        string
	SpoolMaxAge     time.Duration
	RetryInterval   time.Duration
	MaxMessageBytes int64 // relay's per-message cap; larger mail gets download links
	MaxUploadBytes  int64 // request body cap / largest single linked file

	// Download links for large attachments (MinIO + public listener behind
	// the Cloudflare tunnel). All empty → links disabled.
	FilesAddr      string
	MinIOEndpoint  string
	MinIOAccessKey string
	MinIOSecretKey string
	MinIOSecure    bool
	FilesBucket    string
	FilesPublicURL string
	FilesTTL       time.Duration

	// Inbox: Cloudflare Email Routing → Email Worker → POST /inbound on the
	// public listener. Messages in Postgres, attachments + raw .eml in MinIO.
	// Empty InboundSecret or DatabaseURL → inbox disabled.
	InboundSecret string
	DatabaseURL   string
	InboxBucket   string
	InboxNotify   bool // page the phone on new (non-suspicious) mail

	// PublicURL enables the claude.ai connector surface: a bearer-only /mcp
	// (tokens verified against Squawk) served only when the request's Host is
	// this hostname (the tunnel preserves it).
	PublicURL string
	// AuthIssuer is Squawk; AuthServiceID is this service's id there (the
	// audience of connector tokens). Both required with PublicURL.
	AuthIssuer    string
	AuthServiceID string
}

// InboxEnabled reports whether receiving is configured.
func (c Config) InboxEnabled() bool {
	return c.InboundSecret != "" && c.DatabaseURL != "" && c.MinIOEndpoint != "" && c.MinIOAccessKey != "" && c.MinIOSecretKey != ""
}

// FilesEnabled reports whether download links are configured.
func (c Config) FilesEnabled() bool {
	return c.MinIOEndpoint != "" && c.MinIOAccessKey != "" && c.MinIOSecretKey != "" && c.FilesPublicURL != ""
}

func FromEnv() (Config, error) {
	c := Config{
		Addr:               env("EMAIL_ADDR", ":4500"),
		APIKey:             os.Getenv("EMAIL_API_KEY"),
		SMTPHost:           env("SMTP_HOST", "postfix"),
		DefaultFrom:        env("EMAIL_DEFAULT_FROM", "Nathan Blatter <noreply@nathanblatter.com>"),
		AllowedFromDomains: splitList(env("EMAIL_ALLOWED_FROM_DOMAINS", "nathanblatter.com")),
		SESDomains:         splitList(os.Getenv("SES_DOMAINS")),
		SESRegion:          env("SES_REGION", "us-east-1"),
		RedisURL:           os.Getenv("REDIS_URL"),
		IMessageURL:        env("IMESSAGE_API_URL", "http://100.79.61.79:8899"),
		IMessageKey:        os.Getenv("IMESSAGE_API_KEY"),
		IMessageRecipient:  os.Getenv("IMESSAGE_FALLBACK_RECIPIENT"),
		SpoolDir:           env("EMAIL_SPOOL_DIR", "/data/spool"),
		FilesAddr:          env("EMAIL_FILES_ADDR", ":4501"),
		MinIOEndpoint:      os.Getenv("MINIO_ENDPOINT"),
		MinIOAccessKey:     os.Getenv("MINIO_ACCESS_KEY"),
		MinIOSecretKey:     os.Getenv("MINIO_SECRET_KEY"),
		MinIOSecure:        os.Getenv("MINIO_SECURE") == "true",
		FilesBucket:        env("EMAIL_FILES_BUCKET", "email-files"),
		FilesPublicURL:     os.Getenv("EMAIL_FILES_PUBLIC_URL"),
		InboundSecret:      os.Getenv("EMAIL_INBOUND_SECRET"),
		DatabaseURL:        os.Getenv("DATABASE_URL"),
		InboxBucket:        env("EMAIL_INBOX_BUCKET", "email-inbox"),
		InboxNotify:        env("EMAIL_INBOX_NOTIFY", "true") != "false",
		PublicURL:          strings.TrimRight(os.Getenv("EMAIL_PUBLIC_URL"), "/"),
		AuthIssuer:         strings.TrimRight(env("EMAIL_AUTH_ISSUER", "https://squawk.nathanblatter.com"), "/"),
		AuthServiceID:      os.Getenv("EMAIL_AUTH_SERVICE_ID"),
	}
	if c.PublicURL != "" && c.AuthServiceID == "" {
		return c, fmt.Errorf("EMAIL_AUTH_SERVICE_ID is required with EMAIL_PUBLIC_URL (the service id in Squawk)")
	}
	if c.APIKey == "" {
		return c, fmt.Errorf("EMAIL_API_KEY is required")
	}
	// A domain that sends through SES is by definition one we may send as
	// (splitList lower-cases both lists).
	for _, d := range c.SESDomains {
		if !slices.Contains(c.AllowedFromDomains, d) {
			c.AllowedFromDomains = append(c.AllowedFromDomains, d)
		}
	}
	var err error
	if c.SMTPPort, err = envInt("SMTP_PORT", 25); err != nil {
		return c, err
	}
	if c.DailyBudget, err = envInt("EMAIL_DAILY_BUDGET", 250); err != nil {
		return c, err
	}
	if c.PageInterval, err = envDur("EMAIL_PAGE_INTERVAL", 10*time.Minute); err != nil {
		return c, err
	}
	if c.SpoolMaxAge, err = envDur("EMAIL_SPOOL_MAX_AGE", 48*time.Hour); err != nil {
		return c, err
	}
	if c.RetryInterval, err = envDur("EMAIL_RETRY_INTERVAL", time.Minute); err != nil {
		return c, err
	}
	mb, err := envInt("EMAIL_MAX_MESSAGE_MB", 10) // Brevo rejects messages over 10 MB
	if err != nil {
		return c, err
	}
	c.MaxMessageBytes = int64(mb) << 20
	// Uploads are buffered: one JSON /send holding an N MB file takes about
	// 5N MB of memory while it is decoded (measured 2026-12-21), and the api
	// container shares the Docker VM with everything else on the Mini. The
	// old default of 1024 let a single request ask for about 5 GB.
	up, err := envInt("EMAIL_MAX_UPLOAD_MB", DefaultMaxUploadMB)
	if err != nil {
		return c, err
	}
	c.MaxUploadBytes = int64(up) << 20
	if c.FilesTTL, err = envDur("EMAIL_FILES_TTL", 30*24*time.Hour); err != nil {
		return c, err
	}
	if len(c.AllowedFromDomains) == 0 {
		return c, fmt.Errorf("EMAIL_ALLOWED_FROM_DOMAINS must list at least one domain")
	}
	return c, nil
}

func (c Config) SMTPAddr() string { return fmt.Sprintf("%s:%d", c.SMTPHost, c.SMTPPort) }

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return n, nil
}

func envDur(k string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return d, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	return out
}
