package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/bodylimit"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/mcpserver"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
)

// countingBody records how much of a request body the server pulled.
type countingBody struct {
	r io.Reader
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
func (c *countingBody) Close() error { return nil }

// greedyMCP stands in for the go-sdk streamable handler, which does
// io.ReadAll(req.Body) on every POST.
type greedyMCP struct {
	calls int
	got   int
	err   error
}

func (g *greedyMCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.calls++
	b, err := io.ReadAll(r.Body)
	g.got, g.err = len(b), err
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
}

const testUpload = 1 << 20 // the cap newServer uses too

func keyedHandler(t *testing.T, mcp http.Handler) http.Handler {
	t.Helper()
	sp, _ := spool.Open(t.TempDir())
	svc := service.New(&fakeSender{}, nil, sp, quota.New(100, ""), nil, slog.Default(), service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}, MaxBytes: 1 << 20},
	})
	return New(svc, auth.NewStatic("secret"), testUpload, slog.Default(), mcp, nil)
}

func mcpPost(h http.Handler, key string, body *countingBody, declared int64) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/mcp", body)
	req.ContentLength = declared // -1 = chunked, no length announced
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMCPBodyCapOnTheKeyedPort(t *testing.T) {
	limit := bodylimit.Bytes(testUpload)
	over := limit + 1

	t.Run("declared oversize is refused before a byte is read", func(t *testing.T) {
		mcp := &greedyMCP{}
		body := &countingBody{r: io.LimitReader(zeros{}, over)}
		rec := mcpPost(keyedHandler(t, mcp), "secret", body, over)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "too large") {
			t.Fatalf("got %d %s", rec.Code, rec.Body.String())
		}
		if mcp.calls != 0 || body.n != 0 {
			t.Fatalf("the MCP handler ran %d times and %d bytes were read; want neither", mcp.calls, body.n)
		}
	})

	t.Run("undeclared oversize is cut off at the cap", func(t *testing.T) {
		mcp := &greedyMCP{}
		body := &countingBody{r: io.LimitReader(zeros{}, 20*limit)}
		rec := mcpPost(keyedHandler(t, mcp), "secret", body, -1)
		var mbe *http.MaxBytesError
		if rec.Code != http.StatusBadRequest || !errors.As(mcp.err, &mbe) {
			t.Fatalf("got %d, read error %v; want 400 and a MaxBytesError", rec.Code, mcp.err)
		}
		if int64(mcp.got) > limit || body.n > limit+64<<10 {
			t.Fatalf("buffered %d bytes and pulled %d from the client; cap is %d", mcp.got, body.n, limit)
		}
	})

	t.Run("auth still runs first", func(t *testing.T) {
		mcp := &greedyMCP{}
		body := &countingBody{r: io.LimitReader(zeros{}, over)}
		if rec := mcpPost(keyedHandler(t, mcp), "", body, over); rec.Code != http.StatusUnauthorized || mcp.calls != 0 || body.n != 0 {
			t.Fatalf("no key: %d calls=%d read=%d", rec.Code, mcp.calls, body.n)
		}
	})

	t.Run("a body at the cap passes whole", func(t *testing.T) {
		mcp := &greedyMCP{}
		body := &countingBody{r: io.LimitReader(zeros{}, limit)}
		if rec := mcpPost(keyedHandler(t, mcp), "secret", body, limit); rec.Code != 200 || int64(mcp.got) != limit {
			t.Fatalf("got %d, handler saw %d of %d bytes (err %v)", rec.Code, mcp.got, limit, mcp.err)
		}
		mcp = &greedyMCP{}
		body = &countingBody{r: io.LimitReader(zeros{}, limit)}
		if rec := mcpPost(keyedHandler(t, mcp), "secret", body, -1); rec.Code != 200 || int64(mcp.got) != limit {
			t.Fatalf("chunked: got %d, handler saw %d of %d bytes (err %v)", rec.Code, mcp.got, limit, mcp.err)
		}
	})
}

// The send routes take their cap from the same helper, so the number is the
// same on every door.
func TestSendRoutesShareTheMCPCap(t *testing.T) {
	limit := bodylimit.Bytes(testUpload)
	h := keyedHandler(t, nil)
	for _, path := range []string{"/send", "/send/batch", "/send/raw"} {
		body := &countingBody{r: io.MultiReader(strings.NewReader(`{"text":"`), io.LimitReader(letters{}, 4*limit))}
		req := httptest.NewRequest("POST", path, body)
		req.ContentLength = -1
		req.Header.Set("X-API-Key", "secret")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d %s", path, rec.Code, rec.Body.String())
		}
		// MaxBytesReader stops one byte past the cap; the decoder may have
		// asked for a little more in its last read, never the whole body.
		if body.n <= limit || body.n > limit+64<<10 {
			t.Fatalf("%s pulled %d bytes; cap is %d", path, body.n, limit)
		}
	}
}

type keyTransport struct{ key string }

func (k keyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-API-Key", k.key)
	return http.DefaultTransport.RoundTrip(r)
}

// The real MCP handler behind the cap: an ordinary session (initialize, list,
// a tool call, the SSE stream) works exactly as before, and an oversized POST
// is refused by the same server.
func TestRealMCPSessionWorksBehindTheCap(t *testing.T) {
	sp, _ := spool.Open(t.TempDir())
	snd := &fakeSender{}
	svc := service.New(snd, nil, sp, quota.New(100, ""), nil, slog.Default(), service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}, MaxBytes: 1 << 20},
	})
	srv := httptest.NewServer(New(svc, auth.NewStatic("secret"), testUpload, slog.Default(), mcpserver.NewHandler(svc, nil, "test"), nil))
	defer srv.Close()

	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "t", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: keyTransport{"secret"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	tools, err := sess.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) < 5 {
		t.Fatalf("list tools: %v %+v", err, tools)
	}
	// A send with a 256 KB attachment: far under the cap, must go through.
	res, err := sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: "send_email", Arguments: map[string]any{
		"to": []string{"a@x.com"}, "subject": "hi", "text": "body",
		"attachments": []map[string]any{{"filename": "a.bin", "content_base64": strings.Repeat("QUFB", 256<<10/3)}},
	}})
	if err != nil || res.IsError {
		t.Fatalf("send_email: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcpsdk.TextContent).Text; !strings.Contains(txt, `"status":"sent"`) || len(snd.raws) != 1 {
		t.Fatalf("%s (relay saw %d messages)", txt, len(snd.raws))
	}
	res, err = sess.CallTool(ctx, &mcpsdk.CallToolParams{Name: "email_health", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("email_health: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcpsdk.TextContent).Text; !strings.Contains(txt, `"sent_today":1`) || !strings.Contains(txt, `"relay":"ok"`) {
		t.Fatalf("%s", txt)
	}

	// Oversized, over a real connection, with the length announced.
	over := bodylimit.Bytes(testUpload) + 1
	req, _ := http.NewRequest("POST", srv.URL+"/mcp", bytes.NewReader(make([]byte, over)))
	req.Header.Set("X-API-Key", "secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The server may close the connection before the client finishes
		// writing a body it has already refused; that is a refusal too.
		t.Logf("oversized POST ended with a transport error (acceptable): %v", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST over HTTP: %d", resp.StatusCode)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type letters struct{}

func (letters) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}
