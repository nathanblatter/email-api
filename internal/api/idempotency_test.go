package api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mcpserver"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
	"github.com/nathanblatter/email-api/internal/testenv"
)

func keyedServer(t *testing.T) (*httptest.Server, *fakeSender, *idempotency.Store) {
	t.Helper()
	store, err := idempotency.Open(context.Background(), testenv.Pool(t, testenv.CreateDatabase(t)))
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := spool.Open(t.TempDir())
	snd := &fakeSender{}
	svc := service.New(snd, nil, sp, quota.New(100, ""), nil, slog.Default(), service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}, MaxBytes: 1 << 20},
		Keys:   store, KeyWait: time.Millisecond,
	})
	srv := httptest.NewServer(New(svc, auth.NewStatic("secret"), 1<<20, slog.Default(), mcpserver.NewHandler(svc, nil, "test"), nil))
	t.Cleanup(srv.Close)
	return srv, snd, store
}

type headerTransport map[string]string

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func post(t *testing.T, srv *httptest.Server, path, header, ctype string, body io.Reader) (int, map[string]any) {
	t.Helper()
	old := http.DefaultClient.Transport
	defer func() { http.DefaultClient.Transport = old }()
	if header != "" {
		http.DefaultClient.Transport = headerTransport{"Idempotency-Key": header}
	}
	return do(t, srv, "POST", path, "secret", ctype, body)
}

func postJSON(t *testing.T, srv *httptest.Server, path, header, body string) (int, map[string]any) {
	t.Helper()
	return post(t, srv, path, header, "application/json", strings.NewReader(body))
}

// One key, used over HTTP (header, body field) and both MCP tools by the same
// actor: one relay call.
func TestIdempotencyKeyOverHTTPAndMCP(t *testing.T) {
	srv, snd, _ := keyedServer(t)
	code, first := postJSON(t, srv, "/send", "k1", `{"to":"a@x.com","subject":"s","text":"t"}`)
	if code != 200 || first["status"] != "sent" {
		t.Fatalf("%d %v", code, first)
	}
	code, r := postJSON(t, srv, "/send", "", `{"to":"a@x.com","subject":"s","text":"t","idempotency_key":"k1"}`)
	if code != 200 || r["id"] != first["id"] || r["status"] != "sent" || r["idempotency"] != "replayed" {
		t.Fatalf("%d %v", code, r)
	}

	ctx := context.Background()
	sess, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx,
		&mcpsdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: keyTransport{"secret"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	m := map[string]any{"to": []string{"a@x.com"}, "subject": "s", "text": "t", "idempotency_key": "k1"}
	for tool, args := range map[string]any{"send_email": m, "send_batch_email": map[string]any{"messages": []any{m, m}}} {
		res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", tool, err, res)
		}
		if txt := res.Content[0].(*mcpsdk.TextContent).Text; !strings.Contains(txt, first["id"].(string)) || !strings.Contains(txt, `"idempotency":"replayed"`) {
			t.Fatalf("%s: %s", tool, txt)
		}
	}
	if len(snd.raws) != 1 {
		t.Fatalf("relay saw %d messages, want 1", len(snd.raws))
	}

	// The tools tell agents to use it.
	tools, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if strings.HasPrefix(tl.Name, "send_") && !(strings.Contains(tl.Description, "idempotency_key") && strings.Contains(tl.Description, "same key")) {
			t.Errorf("%s does not mention the key: %s", tl.Name, tl.Description)
		}
	}
}

func TestIdempotencyKeyInBatch(t *testing.T) {
	srv, snd, _ := keyedServer(t)
	one := `{"to":"a@x.com","subject":"1","text":"t","idempotency_key":"b1"}`
	two := `{"to":"b@x.com","subject":"2","text":"t","idempotency_key":"b2"}`
	three := `{"to":"c@x.com","subject":"3","text":"t","idempotency_key":"b3"}`
	// The first call got through part of the batch before the caller lost it.
	if code, out := postJSON(t, srv, "/send/batch", "", `{"messages":[`+one+`,`+two+`]}`); code != 200 || out["status"] != "sent" {
		t.Fatalf("%d %v", code, out)
	}
	code, out := postJSON(t, srv, "/send/batch", "", `{"messages":[`+one+`,`+two+`,`+three+`]}`)
	if code != 200 || out["status"] != "sent" || out["sent"].(float64) != 3 || len(snd.raws) != 3 {
		t.Fatalf("%d %v, relay saw %d", code, out, len(snd.raws))
	}
	if code, _ := postJSON(t, srv, "/send/batch", "whole", `{"messages":[`+one+`]}`); code != 400 {
		t.Fatalf("a header on a batch: %d, want 400", code)
	}
}

func TestIdempotencyKeyMultipartAndRaw(t *testing.T) {
	srv, snd, _ := keyedServer(t)
	form := func() (string, io.Reader) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		for k, v := range map[string]string{"to": "a@x.com", "subject": "s", "text": "t", "idempotency_key": "f"} {
			_ = w.WriteField(k, v)
		}
		for _, n := range []string{"one", "two", "three"} { // three fields: parsed in random order
			fw, _ := w.CreateFormFile(n, n+".txt")
			_, _ = fw.Write([]byte(n))
		}
		_ = w.Close()
		return w.FormDataContentType(), &buf
	}
	for i := 0; i < 8; i++ {
		ct, body := form()
		if code, out := post(t, srv, "/send", "", ct, body); code != 200 || out["status"] != "sent" {
			t.Fatalf("form %d: %d %v", i, code, out)
		}
	}
	if len(snd.raws) != 1 {
		t.Fatalf("relay saw %d messages, want 1", len(snd.raws))
	}
	raw := `{"from":"nathan@nathanblatter.com","recipients":["a@x.com"],"raw":"RnJvbTogbmF0aGFuQG5hdGhhbmJsYXR0ZXIuY29tDQpTdWJqZWN0OiBzDQoNCmJvZHkNCg=="}`
	for i := 0; i < 2; i++ {
		if code, out := postJSON(t, srv, "/send/raw", "r", raw); code != 200 || out["status"] != "sent" {
			t.Fatalf("raw %d: %d %v", i, code, out)
		}
	}
	if len(snd.raws) != 2 {
		t.Fatalf("relay saw %d messages, want 2", len(snd.raws))
	}
}

func TestIdempotencyAnswersThatSendNothing(t *testing.T) {
	srv, snd, store := keyedServer(t)
	body := `{"to":"a@x.com","subject":"s","text":"t"}`
	if code, _ := postJSON(t, srv, "/send", "h", `{"to":"a@x.com","subject":"s","text":"t","idempotency_key":"other"}`); code != 400 {
		t.Fatalf("header and field differ: %d", code)
	}
	if code, out := postJSON(t, srv, "/send", strings.Repeat("k", 256), body); code != 400 || out["status"] != "rejected" {
		t.Fatalf("overlong key: %d %v", code, out)
	}
	if len(snd.raws) != 0 {
		t.Fatalf("relay saw %d messages", len(snd.raws))
	}

	if code, _ := postJSON(t, srv, "/send", "k", body); code != 200 {
		t.Fatal(code)
	}
	if code, out := postJSON(t, srv, "/send", "k", `{"to":"b@x.com","subject":"s","text":"t"}`); code != 400 || out["status"] != "rejected" {
		t.Fatalf("same key, different message: %d %v", code, out)
	}

	// The first request is still being sent: not a success, not a rejection.
	inFlight := `{"to":"c@x.com","subject":"s","text":"t","idempotency_key":"busy"}`
	snd.fail = nil
	hold := &holdSender{entered: make(chan struct{}), release: make(chan struct{})}
	sp, _ := spool.Open(t.TempDir())
	svc := service.New(hold, nil, sp, quota.New(100, ""), nil, slog.Default(), service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}}, Keys: store})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.Send(auth.WithActor(context.Background(), "env"),
			&mail.Message{To: mail.AddrList{"c@x.com"}, Subject: "s", Text: "t", IdempotencyKey: "busy"})
	}()
	<-hold.entered
	if code, out := postJSON(t, srv, "/send", "", inFlight); code != 503 || out["status"] != "in_progress" {
		t.Fatalf("in flight: %d %v", code, out)
	}
	if code, out := postJSON(t, srv, "/send/batch", "", `{"messages":[`+inFlight+`]}`); code != 200 || out["status"] != "in_progress" || out["in_progress"].(float64) != 1 || out["rejected"].(float64) != 0 {
		t.Fatalf("in flight batch: %d %v", code, out)
	}
	close(hold.release)
	<-done
	if code, out := postJSON(t, srv, "/send", "", inFlight); code != 200 || out["status"] != "sent" {
		t.Fatalf("after it finished: %d %v", code, out)
	}
	if len(snd.raws) != 1 {
		t.Fatalf("relay saw %d messages, want 1", len(snd.raws))
	}
}

type holdSender struct{ entered, release chan struct{} }

func (h *holdSender) Send(context.Context, string, []string, []byte) error {
	close(h.entered)
	<-h.release
	return nil
}
func (h *holdSender) Ping(context.Context) error { return nil }
