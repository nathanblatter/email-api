// Package bodylimit is the one place the request-body cap is worked out. The
// send routes and both /mcp doors (the keyed port and the public connector)
// use it, so EMAIL_MAX_UPLOAD_MB means the same thing on every route that
// accepts a message.
package bodylimit

import (
	"net/http"
)

// Bytes is the largest request body accepted for an upload cap of maxUpload
// bytes. Attachments travel base64-encoded in JSON, which inflates them by
// about 4/3; the extra megabyte is room for the rest of the message. A cap of
// zero or less leaves only that megabyte.
func Bytes(maxUpload int64) int64 {
	if maxUpload < 0 {
		maxUpload = 0
	}
	return maxUpload*4/3 + 1<<20
}

// Reader caps r.Body at Bytes(maxUpload). Reading past the cap fails with
// *http.MaxBytesError; nothing beyond it is read.
func Reader(r *http.Request, maxUpload int64) {
	r.Body = http.MaxBytesReader(nil, r.Body, Bytes(maxUpload))
}

// Handler caps the body of every request to next. A request that declares a
// larger Content-Length is refused with 413 before any of it is read; one
// that does not declare a length (chunked) is cut off at the cap, so next's
// read fails instead of growing without bound.
func Handler(maxUpload int64, next http.Handler) http.Handler {
	limit := Bytes(maxUpload)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			// Tell the server not to drain what the client is still sending.
			w.Header().Set("Connection", "close")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"request body too large"}` + "\n"))
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
