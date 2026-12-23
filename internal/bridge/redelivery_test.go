package bridge

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nathanblatter/email-api/internal/api"
	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/idempotency"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/quota"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/spool"
	"github.com/nathanblatter/email-api/internal/testenv"
)

type slowRelay struct {
	calls atomic.Int32
	delay time.Duration
}

func (r *slowRelay) Send(context.Context, string, []string, []byte) error {
	r.calls.Add(1)
	time.Sleep(r.delay)
	return nil
}
func (r *slowRelay) Ping(context.Context) error { return nil }

// The bridge gives up waiting on a slow send, the message stays on the queue
// and SQS delivers it again: one email.
func TestRedeliveryAfterTimeoutSendsOnce(t *testing.T) {
	keys, err := idempotency.Open(context.Background(), testenv.Pool(t, testenv.CreateDatabase(t)))
	if err != nil {
		t.Fatal(err)
	}
	sp, err := spool.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	relay := &slowRelay{delay: 2 * time.Second}
	svc := service.New(relay, nil, sp, quota.New(100, ""), nil, log, service.Options{
		Policy: mail.Policy{DefaultFrom: "noreply@nathanblatter.com", AllowedDomains: []string{"nathanblatter.com"}}, Keys: keys})
	srv := httptest.NewServer(api.New(svc, auth.NewStatic("k"), 1<<20, log, nil, nil))
	defer srv.Close()

	client := &http.Client{Timeout: time.Second}
	sender := &HTTPSender{BaseURL: srv.URL, APIKey: "k", Client: client}
	q := &fakeQueue{msgs: []Message{{ID: "sqs-1", Handle: "h1", Body: goodBody}}}
	runOnce(t, q, sender)
	if n := relay.calls.Load(); n != 1 || len(q.deletedHandles()) != 0 {
		t.Fatalf("first delivery: %d relay calls, deleted %v; want 1 call and the message kept", n, q.deletedHandles())
	}

	client.Timeout = 30 * time.Second
	q = &fakeQueue{msgs: []Message{{ID: "sqs-1", Handle: "h2", Body: goodBody}}}
	runOnceWithin(t, q, sender, 20*time.Second)
	if got := q.deletedHandles(); len(got) != 1 || got[0] != "h2" {
		t.Fatalf("redelivery should be settled and deleted; deleted = %v", got)
	}
	if n := relay.calls.Load(); n != 1 {
		t.Fatalf("relay was called %d times, want 1", n)
	}
	// Another queue message with the same text is another email.
	q = &fakeQueue{msgs: []Message{{ID: "sqs-2", Handle: "h3", Body: goodBody}}}
	runOnceWithin(t, q, sender, 20*time.Second)
	if n := relay.calls.Load(); n != 2 {
		t.Fatalf("relay was called %d times, want 2", n)
	}
}

// The key travels as a header only: an older api container ignores a header
// it does not know but answers 400 to a body field, and the bridge drops mail
// on a 400.
func TestSQSIDIsSentAsHeaderNotBody(t *testing.T) {
	var key, body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key, body = r.Header.Get("Idempotency-Key"), string(b)
		_, _ = io.WriteString(w, `{"status":"sent"}`)
	}))
	defer srv.Close()
	runOnce(t, &fakeQueue{msgs: []Message{{ID: "sqs-1", Handle: "h1", Body: goodBody}}}, &HTTPSender{BaseURL: srv.URL, APIKey: "k"})
	if key != "sqs-1" || body != goodBody {
		t.Fatalf("header %q, body %s", key, body)
	}
}

// 503 in_progress keeps the message on the queue.
func TestInProgressIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status":"in_progress"}`)
	}))
	defer srv.Close()
	if out, _, _ := (&HTTPSender{BaseURL: srv.URL}).Send(context.Background(), Request{To: "u@x.com", Key: "sqs-1"}); out != Retry {
		t.Fatalf("outcome = %v, want retry", out)
	}
}
