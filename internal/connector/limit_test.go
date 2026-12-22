package connector

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nathanblatter/email-api/internal/bodylimit"
)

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

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// The public connector's /mcp is the same handler as the keyed port's and
// reads the whole body too, so it gets the same cap from the same helper.
func TestPublicMCPBodyCap(t *testing.T) {
	const upload = 1 << 20
	limit := bodylimit.Bytes(upload)
	sq := newSquawk(t)

	var calls, got int
	var readErr error
	mcp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, err := io.ReadAll(r.Body) // what the go-sdk streamable handler does
		got, readErr = len(b), err
		if err != nil {
			http.Error(w, "failed to read body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(200)
	})
	h, host, err := Handler(Config{PublicURL: "https://email.example.test", Issuer: sq.srv.URL, ServiceID: "svc_mail", MaxUploadBytes: upload}, mcp)
	if err != nil {
		t.Fatal(err)
	}
	// Through the host split, as in production.
	split := SplitByHost(host, h, http.NotFoundHandler())
	post := func(path, token string, size, declared int64) (*httptest.ResponseRecorder, *countingBody) {
		calls, got, readErr = 0, 0, nil
		body := &countingBody{r: io.LimitReader(zeros{}, size)}
		req := httptest.NewRequest("POST", path, body)
		req.Host = host
		req.ContentLength = declared
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		split.ServeHTTP(rec, req)
		return rec, body
	}
	owner := sq.token(t, "svc_mail", "write")

	for _, p := range []string{"/mcp", "/mcp/x"} {
		// Announced oversize: refused with 413, nothing read, handler not run.
		rec, body := post(p, owner, limit+1, limit+1)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "too large") || calls != 0 || body.n != 0 {
			t.Fatalf("%s declared oversize: %d calls=%d read=%d", p, rec.Code, calls, body.n)
		}
		// Chunked oversize: the read stops at the cap.
		rec, body = post(p, owner, 20*limit, -1)
		var mbe *http.MaxBytesError
		if rec.Code != http.StatusBadRequest || !errors.As(readErr, &mbe) || int64(got) > limit || body.n > limit+64<<10 {
			t.Fatalf("%s chunked oversize: %d err=%v buffered=%d pulled=%d cap=%d", p, rec.Code, readErr, got, body.n, limit)
		}
		// At the cap: untouched.
		if rec, _ = post(p, owner, limit, limit); rec.Code != 200 || int64(got) != limit {
			t.Fatalf("%s at the cap: %d handler saw %d of %d", p, rec.Code, got, limit)
		}
	}
	// The guard still runs first: no token, or someone who is not the owner,
	// is turned away without the body being touched.
	if rec, body := post("/mcp", "", limit+1, limit+1); rec.Code != 401 || calls != 0 || body.n != 0 {
		t.Fatalf("no token: %d calls=%d read=%d", rec.Code, calls, body.n)
	}
	if rec, body := post("/mcp", sq.tokenFor(t, "usr:usr_abc123", "svc_mail", "write"), limit+1, -1); rec.Code != 403 || calls != 0 || body.n != 0 {
		t.Fatalf("not the owner: %d calls=%d read=%d", rec.Code, calls, body.n)
	}
}
