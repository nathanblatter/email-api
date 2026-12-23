package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nathanblatter/email-api/internal/api"
	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mcpserver"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
)

// heldRelay is a relay that takes a message only when told to.
type heldRelay struct{ started, release chan struct{} }

func (h *heldRelay) Send(ctx context.Context, _ string, _ []string, _ []byte) error {
	close(h.started)
	select {
	case <-h.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (h *heldRelay) Ping(context.Context) error { return nil }

type running struct {
	url    string
	relay  *heldRelay
	signal context.CancelFunc
	exited chan error
}

func start(t *testing.T, limit time.Duration, background <-chan struct{}) *running {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sp, err := spool.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &running{relay: &heldRelay{make(chan struct{}), make(chan struct{})}, exited: make(chan error, 1)}
	svc := service.New(r.relay, nil, sp, quota.New(100, ""), nil, log, service.Options{
		Policy: mail.Policy{DefaultFrom: "Test <noreply@example.com>", AllowedDomains: []string{"example.com"}, MaxBytes: 1 << 20}})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.signal = cancel
	h := api.New(svc, auth.NewStatic("test-key"), 1<<20, log, endStreams(ctx, mcpserver.NewHandler(svc, nil, "test")), nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	t.Cleanup(func() { srv.Close() })
	r.url = "http://" + ln.Addr().String()
	go func() { r.exited <- serve(ctx, log, limit, background, endpoint{"api", srv, ln}) }()
	return r
}

type reply struct {
	code int
	body string
	err  error
}

func (r *running) send() <-chan reply {
	out := make(chan reply, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, r.url+"/send", strings.NewReader(`{"to":["a@example.org"],"subject":"s","text":"t"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", "test-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- reply{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		out <- reply{resp.StatusCode, string(b), err}
	}()
	return out
}

func within[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func stillRunning(t *testing.T, r *running) {
	t.Helper()
	select {
	case err := <-r.exited:
		t.Fatalf("exited with work in flight (err %v)", err)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestShutdownFinishesTheSendInFlight(t *testing.T) {
	r := start(t, 10*time.Second, closed())
	got := r.send()
	within(t, "the relay to be called", r.relay.started)
	r.signal()
	stillRunning(t, r)
	close(r.relay.release)
	if a := within(t, "the caller's answer", got); a.err != nil || a.code != http.StatusOK || !strings.Contains(a.body, `"sent"`) {
		t.Fatalf("send across a shutdown: %+v", a)
	}
	if err := within(t, "exit", r.exited); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownWaitsForTheRetryLoop(t *testing.T) {
	retries := make(chan struct{})
	r := start(t, 10*time.Second, retries)
	r.signal()
	stillRunning(t, r)
	close(retries)
	if err := within(t, "exit", r.exited); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownGivesUpAtTheLimit(t *testing.T) {
	r := start(t, 100*time.Millisecond, closed())
	r.send()
	within(t, "the relay to be called", r.relay.started)
	r.signal()
	if err := within(t, "exit", r.exited); err == nil {
		t.Fatal("work was cut off but serve reported a clean shutdown")
	}
	close(r.relay.release)
}

type keyed struct{}

func (keyed) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-API-Key", "test-key")
	return http.DefaultTransport.RoundTrip(r)
}

// An MCP client keeps an event stream open for as long as it lives. It must not
// hold every deploy up for the whole limit.
func TestShutdownEndsIdleMCPStreams(t *testing.T) {
	r := start(t, 10*time.Second, closed())
	streaming := make(chan struct{}, 8)
	hc := &http.Client{Transport: noteGET{keyed{}, streaming}}
	c := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	sess, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: r.url + "/mcp", HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	within(t, "the client's event stream", streaming)
	begin := time.Now()
	r.signal()
	if err := within(t, "exit", r.exited); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("an idle event stream held shutdown up for %s", d)
	}
}

// noteGET reports each event stream the server has opened.
type noteGET struct {
	next http.RoundTripper
	seen chan struct{}
}

func (n noteGET) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := n.next.RoundTrip(r)
	if err == nil && r.Method == http.MethodGet && resp.StatusCode == http.StatusOK {
		n.seen <- struct{}{}
	}
	return resp, err
}

func TestShutdownTimesAreInOrder(t *testing.T) {
	if send := mail.DialTimeout + mail.SendTimeout; drainLimit < send+30*time.Second {
		t.Errorf("drainLimit %s leaves less than 30 s after the slowest send (%s)", drainLimit, send)
	}
	b, err := os.ReadFile("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^    stop_grace_period: (\S+)$`).FindSubmatch(b)
	if m == nil {
		t.Fatal("docker-compose.yml sets no stop_grace_period: Docker would kill the api after 10 s")
	}
	grace, err := time.ParseDuration(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if grace < drainLimit+5*time.Second {
		t.Errorf("stop_grace_period %s must be at least 5 s above drainLimit %s", grace, drainLimit)
	}
}
