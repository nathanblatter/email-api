// Package connector is the public surface for Claude's phone/web connector:
// an RFC 9728 protected resource whose authorization server is Squawk
// (https://squawk.nathanblatter.com). Squawk runs the OAuth 2.1 flow and
// Nathan approves each connector there with his passkey; this package only
// verifies the ES256 tokens Squawk mints for this service and attributes the
// resulting sends to a fixed actor.
//
// Served only when the request's Host is the public hostname (the tunnel
// preserves it); everything else on that hostname answers 404, whatever the
// tunnel chooses to forward.
package connector

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	squawk "github.com/nathanblatter/squawk/client"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/bodylimit"
)

// Actor is how connector traffic shows up on sends and in logs.
const Actor = "claude-connector"

// Subject is the sub claim Squawk puts on tokens the owner approved with the
// owner passkey. Nothing else may use the public surface: a pool user
// ("usr:<id>") or a service ("svc:<id>") is refused whatever its scope.
const Subject = "owner"

// Config is what the public mux needs.
type Config struct {
	PublicURL string     // https origin the tunnel forwards, e.g. https://email.nathanblatter.com
	Issuer    string     // Squawk, e.g. https://squawk.nathanblatter.com
	ServiceID string     // this service's id in Squawk (the token audience)
	Mail      *MailSetup // optional: the owner-only Apple Mail setup page at /mail
	// MaxUploadBytes is the upload cap (EMAIL_MAX_UPLOAD_MB), applied to /mcp
	// bodies exactly as on the keyed port. Zero leaves room for a plain
	// message only (see bodylimit.Bytes).
	MaxUploadBytes int64
}

// Handler builds the public mux and returns it with the public hostname.
func Handler(cfg Config, mcp http.Handler) (http.Handler, string, error) {
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") {
		return nil, "", fmt.Errorf("EMAIL_PUBLIC_URL must be an https origin with no path, got %q", cfg.PublicURL)
	}
	if cfg.Issuer == "" || cfg.ServiceID == "" {
		return nil, "", fmt.Errorf("EMAIL_AUTH_ISSUER and EMAIL_AUTH_SERVICE_ID are required with EMAIL_PUBLIC_URL")
	}
	origin := u.Scheme + "://" + u.Host
	v := squawk.NewVerifier(cfg.Issuer, cfg.ServiceID, squawk.WithResource(origin+"/mcp"))
	guard := func(next http.Handler) http.Handler {
		return squawk.RequireToken(v)(squawk.RequireScope("write")(OwnerOnly(withActor(next))))
	}
	pm := http.NewServeMux()
	pm.Handle("GET /.well-known/oauth-protected-resource/mcp", squawk.ProtectedResourceMetadata(v, "email-api", []string{"read", "write"}))
	// Capped inside the guard: a request without a valid owner token is
	// refused before its size matters, and an oversized one before it is read.
	mcp = bodylimit.Handler(cfg.MaxUploadBytes, mcp)
	pm.Handle("/mcp", guard(mcp))
	pm.Handle("/mcp/", guard(mcp))
	if cfg.Mail != nil {
		cfg.Mail.mount(pm, origin, cfg.Issuer, v)
	}
	return pm, u.Hostname(), nil
}

// OwnerOnly runs after RequireToken and refuses every subject but the owner.
func OwnerOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, ok := squawk.FromContext(r.Context())
		if !ok || c.Subject != Subject {
			w.Header().Set("WWW-Authenticate", `Bearer realm="auth", error="insufficient_scope", error_description="owner only"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"owner_only"}` + "\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withActor stamps connector requests with the fixed actor name.
func withActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(auth.WithActor(r.Context(), Actor)))
	})
}

// SplitByHost routes requests for publicHost to pub and everything else to
// private. A direct Tailscale request carries the IP (or a *.ts.net name) and
// stays on the private side.
func SplitByHost(publicHost string, pub, private http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if strings.EqualFold(host, publicHost) {
			pub.ServeHTTP(w, r)
			return
		}
		private.ServeHTTP(w, r)
	})
}
