// Package api is the HTTP surface. It mirrors imessage-api: X-API-Key auth,
// GET /health open, everything else keyed. JSON in, JSON out, plus a
// multipart form for sending files straight from curl.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/nathanblatter/email-api/internal/auth"
	"github.com/nathanblatter/email-api/internal/bodylimit"
	"github.com/nathanblatter/email-api/internal/inbox"
	"github.com/nathanblatter/email-api/internal/mail"
	"github.com/nathanblatter/email-api/internal/service"
	"github.com/nathanblatter/email-api/internal/ui"
)

type Server struct {
	svc      *service.Service
	keys     auth.Keys
	maxBytes int64 // request body cap: must admit files that will become links
	log      *slog.Logger
}

// New builds the keyed API. maxUpload is the request-body cap (larger than
// the message limit, since oversized attachments become download links).
func New(svc *service.Service, keys auth.Keys, maxUpload int64, log *slog.Logger, mcp http.Handler, in *inbox.Service) http.Handler {
	s := &Server{svc: svc, keys: keys, maxBytes: maxUpload, log: log}
	mux := http.NewServeMux()
	// The inbox web app: static files only, no key needed to load the shell;
	// every data call it makes goes through the keyed routes below.
	mux.Handle("/", ui.Handler())
	s.mountInbox(mux, in)
	mux.HandleFunc("GET /health", s.health)
	// Liveness for the container healthcheck: answers from this process alone
	// and never touches a dependency. /health is the deep check.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.Handle("POST /send", s.auth(http.HandlerFunc(s.send)))
	mux.Handle("POST /send/batch", s.auth(http.HandlerFunc(s.sendBatch)))
	mux.Handle("POST /send/raw", s.auth(http.HandlerFunc(s.sendRaw)))
	mux.Handle("GET /queue", s.auth(http.HandlerFunc(s.queue)))
	mux.Handle("POST /queue/retry", s.auth(http.HandlerFunc(s.retry)))
	if mcp != nil {
		// The MCP handler reads the whole body into memory, so it gets the
		// same cap as the send routes. Auth runs first.
		mcp = bodylimit.Handler(maxUpload, mcp)
		mux.Handle("/mcp", s.auth(mcp))
		mux.Handle("/mcp/", s.auth(mcp))
	}
	return mux
}

// auth resolves the key to an actor and stores it on the context so sends
// and reads are attributed to the consumer that made them.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actor, ok := s.keys.Lookup(r.Context(), auth.Extract(r))
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithActor(r.Context(), actor)))
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.svc.Health(r.Context()))
}

// parseMessage accepts application/json or multipart/form-data. In the form
// variant, every file field becomes an attachment and the other fields map
// 1:1 to the JSON names (to/cc/bcc may repeat or be comma-separated).
func (s *Server) parseMessage(r *http.Request) (*mail.Message, error) {
	ct := r.Header.Get("Content-Type")
	bodylimit.Reader(r, s.maxBytes)
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			return nil, &mail.ValidationError{Msg: "bad multipart form: " + err.Error()}
		}
		f := r.MultipartForm
		m := &mail.Message{
			From:    first(f.Value["from"]),
			To:      mail.AddrList(f.Value["to"]),
			Cc:      mail.AddrList(f.Value["cc"]),
			Bcc:     mail.AddrList(f.Value["bcc"]),
			ReplyTo: first(f.Value["reply_to"]),
			Subject: first(f.Value["subject"]),
			Text:    first(f.Value["text"]),
			HTML:    first(f.Value["html"]),

			IdempotencyKey: first(f.Value["idempotency_key"]),
		}
		asLink := map[string]bool{}
		for _, v := range f.Value["as_link"] {
			for _, n := range strings.Split(v, ",") {
				asLink[strings.TrimSpace(n)] = true
			}
		}
		for _, fhs := range f.File {
			for _, fh := range fhs {
				file, err := fh.Open()
				if err != nil {
					return nil, err
				}
				b, err := io.ReadAll(file)
				file.Close()
				if err != nil {
					return nil, err
				}
				ctype := fh.Header.Get("Content-Type")
				if ctype == "application/octet-stream" {
					ctype = "" // generic client default; let the filename decide
				}
				m.Attachments = append(m.Attachments, mail.Attachment{Filename: fh.Filename, ContentType: ctype, Content: b,
					AsLink: asLink["all"] || asLink[fh.Filename]})
			}
		}
		return m, nil
	}
	var m mail.Message
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, &mail.ValidationError{Msg: "request body too large"}
		}
		return nil, &mail.ValidationError{Msg: "invalid JSON body: " + err.Error()}
	}
	return &m, nil
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	m, err := s.parseMessage(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if m.IdempotencyKey, err = idempotencyKey(r, m.IdempotencyKey); err != nil {
		s.fail(w, err)
		return
	}
	res, err := s.svc.Send(r.Context(), m)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeResult(w, res)
}

const idempotencyHeader = "Idempotency-Key"

// idempotencyKey takes the key from the header or the body field.
func idempotencyKey(r *http.Request, field string) (string, error) {
	h := strings.TrimSpace(r.Header.Get(idempotencyHeader))
	if field = strings.TrimSpace(field); h == "" {
		return field, nil
	}
	if field != "" && field != h {
		return "", &mail.ValidationError{Msg: "the Idempotency-Key header and idempotency_key differ; send one of them"}
	}
	return h, nil
}

// writeResult maps one accepted or undecided result to its status code. An
// undecided one is a 503: a 2xx would tell the caller to stop asking while
// the first attempt can still fail.
func writeResult(w http.ResponseWriter, res service.Result) {
	code := http.StatusOK
	switch res.Status {
	case "queued":
		code = http.StatusAccepted
	case service.StatusInProgress:
		w.Header().Set("Retry-After", "15")
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, res)
}

type batchRequest struct {
	Messages []*mail.Message `json:"messages"`
}

type batchResponse struct {
	Status   string `json:"status"` // sent | partial | queued | rejected | in_progress
	Sent     int    `json:"sent"`
	Queued   int    `json:"queued"`
	Rejected int    `json:"rejected"`
	// InProgress counts repeats whose first request has no result yet.
	InProgress int              `json:"in_progress,omitempty"`
	Results    []service.Result `json:"results"`
}

func (s *Server) sendBatch(w http.ResponseWriter, r *http.Request) {
	bodylimit.Reader(r, s.maxBytes)
	var req batchRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.fail(w, &mail.ValidationError{Msg: "invalid JSON body: " + err.Error()})
		return
	}
	if r.Header.Get(idempotencyHeader) != "" {
		// One key cannot name several messages, and ignoring it would leave the
		// caller believing a repeat is safe.
		s.fail(w, &mail.ValidationError{Msg: "a batch takes no Idempotency-Key header; set idempotency_key on each message"})
		return
	}
	if len(req.Messages) == 0 {
		s.fail(w, &mail.ValidationError{Msg: "messages must be a non-empty array"})
		return
	}
	writeJSON(w, http.StatusOK, Summarize(s.svc.SendBatch(r.Context(), req.Messages)))
}

// Summarize rolls per-message results into one batch verdict.
func Summarize(results []service.Result) batchResponse {
	b := batchResponse{Results: results}
	for _, r := range results {
		switch r.Status {
		case "sent":
			b.Sent++
		case "queued":
			b.Queued++
		case service.StatusInProgress:
			b.InProgress++
		default:
			b.Rejected++
		}
	}
	switch {
	case b.Rejected == len(results):
		b.Status = "rejected"
	case b.Sent == len(results):
		b.Status = "sent"
	case b.InProgress == len(results):
		b.Status = service.StatusInProgress
	case b.Queued == len(results):
		b.Status = "queued"
	default:
		b.Status = "partial"
	}
	return b
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	q, err := s.svc.Queue()
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(q), "queued": q})
}

func (s *Server) retry(w http.ResponseWriter, r *http.Request) {
	d, rem, dead := s.svc.RetryOnce(r.Context())
	writeJSON(w, http.StatusOK, map[string]int{"delivered": d, "remaining": rem, "dead": dead})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	if service.IsValidation(err) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"status": "rejected", "error": err.Error()})
		return
	}
	s.log.Error("request failed", "err", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"status": "failed", "error": err.Error()})
}
