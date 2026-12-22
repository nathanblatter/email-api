package imapd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-smtp"
)

// sendAPI stands in for the API's POST /send/raw and records what it was sent.
type sendAPI struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	body   string
	calls  []sendCall
}

type sendCall struct {
	Path, Key  string
	From       string   `json:"from"`
	Recipients []string `json:"recipients"`
	Raw        []byte   `json:"raw"`
}

func newSendAPI(t *testing.T) *sendAPI {
	t.Helper()
	a := &sendAPI{status: http.StatusOK, body: `{"status":"sent"}`}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := sendCall{Path: r.Method + " " + r.URL.Path, Key: r.Header.Get("X-API-Key")}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &c)
		a.mu.Lock()
		a.calls = append(a.calls, c)
		status, body := a.status, a.body
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *sendAPI) answer(status int, body string) {
	a.mu.Lock()
	a.status, a.body = status, body
	a.mu.Unlock()
}

func (a *sendAPI) taken() []sendCall {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.calls
	a.calls = nil
	return out
}

func smtpGateway(api *sendAPI) *Gateway {
	return &Gateway{cfg: Config{Address: testAddress, SendURL: api.URL, SendKey: "test-gateway-key", MaxBytes: 2048}, log: quietLog()}
}

func smtpCode(t *testing.T, err error) int {
	t.Helper()
	var se *smtp.SMTPError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v, want an SMTP error", err)
	}
	return se.Code
}

const testMail = "From: Owner <owner@example.test>\r\nTo: friend@example.test\r\nSubject: hello\r\n\r\nbody\r\n"

func TestSMTPNothingWithoutLogin(t *testing.T) {
	api := newSendAPI(t)
	s := &smtpSession{g: smtpGateway(api)}
	if err := s.Mail(testAddress, nil); !errors.Is(err, smtp.ErrAuthRequired) {
		t.Errorf("MAIL FROM before login: %v, want ErrAuthRequired", err)
	}
	if err := s.Rcpt("friend@example.test", nil); !errors.Is(err, smtp.ErrAuthRequired) {
		t.Errorf("RCPT TO before login: %v, want ErrAuthRequired", err)
	}
	if code := smtpCode(t, s.Data(strings.NewReader(testMail))); code != 503 {
		t.Errorf("DATA before login: %d, want 503", code)
	}
	if calls := api.taken(); len(calls) != 0 {
		t.Fatalf("the API was called %d times without a login", len(calls))
	}
}

func TestSMTPOnlyPlainAuth(t *testing.T) {
	s := &smtpSession{g: smtpGateway(newSendAPI(t))}
	if got := s.AuthMechanisms(); len(got) != 1 || got[0] != "PLAIN" {
		t.Errorf("mechanisms = %v, want [PLAIN]", got)
	}
	if _, err := s.Auth("LOGIN"); !errors.Is(err, smtp.ErrAuthUnknownMechanism) {
		t.Errorf("Auth(LOGIN) = %v, want ErrAuthUnknownMechanism", err)
	}
}

func TestSMTPMailFromMustBeTheAccount(t *testing.T) {
	api := newSendAPI(t)
	s := &smtpSession{g: smtpGateway(api), device: "Test Phone"}
	for _, from := range []string{"someone-else@example.test", "owner@example.test.evil.test", "", "owner@example.tes"} {
		if code := smtpCode(t, s.Mail(from, nil)); code != 553 {
			t.Errorf("MAIL FROM %q: %d, want 553", from, code)
		}
		if s.from != "" {
			t.Fatalf("MAIL FROM %q was refused but left from = %q", from, s.from)
		}
	}
	// A refused MAIL FROM leaves nothing to send.
	_ = s.Rcpt("friend@example.test", nil)
	if code := smtpCode(t, s.Data(strings.NewReader(testMail))); code != 503 {
		t.Errorf("DATA after a refused MAIL FROM: %d, want 503", code)
	}
	if calls := api.taken(); len(calls) != 0 {
		t.Fatalf("the API was called %d times after a refused MAIL FROM", len(calls))
	}
	// Case and padding do not matter; what is passed on is the configured address.
	if err := s.Mail("  OWNER@Example.Test ", nil); err != nil {
		t.Fatalf("MAIL FROM the account in another case: %v", err)
	}
	if s.from != testAddress {
		t.Errorf("from = %q, want %q", s.from, testAddress)
	}
}

func TestSMTPDataGoesToSendRaw(t *testing.T) {
	api := newSendAPI(t)
	s := &smtpSession{g: smtpGateway(api), device: "Test Phone"}
	if err := s.Mail(testAddress, nil); err != nil {
		t.Fatal(err)
	}
	// No recipient yet.
	if code := smtpCode(t, s.Data(strings.NewReader(testMail))); code != 503 {
		t.Errorf("DATA without a recipient: %d, want 503", code)
	}
	_ = s.Rcpt("friend@example.test", nil)
	_ = s.Rcpt("hidden@example.test", nil)
	if err := s.Data(strings.NewReader(testMail)); err != nil {
		t.Fatalf("DATA: %v", err)
	}
	calls := api.taken()
	if len(calls) != 1 {
		t.Fatalf("the API was called %d times, want 1", len(calls))
	}
	c := calls[0]
	if c.Path != "POST /send/raw" || c.Key != "test-gateway-key" {
		t.Errorf("request = %s with key %q", c.Path, c.Key)
	}
	if c.From != testAddress || strings.Join(c.Recipients, ",") != "friend@example.test,hidden@example.test" {
		t.Errorf("from = %q, recipients = %v", c.From, c.Recipients)
	}
	if !bytes.Equal(c.Raw, []byte(testMail)) {
		t.Errorf("raw message changed on the way: %q", c.Raw)
	}

	// RSET forgets the envelope but not the login.
	s.Reset()
	if s.from != "" || s.rcpts != nil || s.device == "" {
		t.Errorf("after Reset: from = %q, rcpts = %v, device = %q", s.from, s.rcpts, s.device)
	}
}

func TestSMTPDataSizeLimit(t *testing.T) {
	api := newSendAPI(t)
	s := &smtpSession{g: smtpGateway(api), device: "Test Phone"}
	_ = s.Mail(testAddress, nil)
	_ = s.Rcpt("friend@example.test", nil)
	if err := s.Data(strings.NewReader(strings.Repeat("x", 2048))); err != nil {
		t.Errorf("a message exactly at the limit: %v", err)
	}
	if code := smtpCode(t, s.Data(strings.NewReader(strings.Repeat("x", 2049)))); code != 552 {
		t.Errorf("a message one byte over: %d, want 552", code)
	}
	if calls := api.taken(); len(calls) != 1 {
		t.Fatalf("the API was called %d times, want 1 (the oversized one must not be sent)", len(calls))
	}
}

// What the API answers decides whether Mail keeps the message to retry (4xx
// SMTP codes) or shows the user an error (5xx).
func TestSMTPDataMapsAPIAnswer(t *testing.T) {
	api := newSendAPI(t)
	s := &smtpSession{g: smtpGateway(api), device: "Test Phone"}
	_ = s.Mail(testAddress, nil)
	_ = s.Rcpt("friend@example.test", nil)
	for _, tc := range []struct {
		status   int
		body     string
		wantCode int // 0 = accepted
		wantText string
	}{
		{http.StatusOK, `{"status":"sent"}`, 0, ""},
		{http.StatusAccepted, `{"status":"queued"}`, 0, ""},
		{http.StatusBadRequest, `{"error":"from domain not allowed"}`, 554, "from domain not allowed"},
		{http.StatusUnauthorized, `{"error":"invalid api key"}`, 554, "invalid api key"},
		{http.StatusRequestEntityTooLarge, `not json`, 554, "413"},
		{http.StatusTooManyRequests, `{"error":"daily budget reached"}`, 451, ""},
		{http.StatusInternalServerError, `{"error":"boom"}`, 451, ""},
		{http.StatusBadGateway, ``, 451, ""},
	} {
		api.answer(tc.status, tc.body)
		err := s.Data(strings.NewReader(testMail))
		if tc.wantCode == 0 {
			if err != nil {
				t.Errorf("API %d: %v, want accepted", tc.status, err)
			}
			continue
		}
		var se *smtp.SMTPError
		if !errors.As(err, &se) || se.Code != tc.wantCode {
			t.Errorf("API %d: %v, want SMTP %d", tc.status, err, tc.wantCode)
			continue
		}
		if !strings.Contains(se.Message, tc.wantText) {
			t.Errorf("API %d: message %q does not carry %q", tc.status, se.Message, tc.wantText)
		}
		if tc.wantCode == 451 && strings.Contains(se.Message, "boom") {
			t.Errorf("API %d: a server-side error text was passed to the client: %q", tc.status, se.Message)
		}
	}

	// API unreachable: temporary failure, so Mail keeps the message in its outbox.
	api.Close()
	if code := smtpCode(t, s.Data(strings.NewReader(testMail))); code != 451 {
		t.Errorf("API unreachable: %d, want 451", code)
	}
}
