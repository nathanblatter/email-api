// Package testenv gives tests the two outside things the mail gateway and the
// device store cannot run without: a Postgres database and an S3 bucket.
//
// Postgres is real, because the code under test is mostly SQL: set
// EMAIL_TEST_DATABASE_URL to any database on a disposable server, for example
// postgres://postgres:postgres@127.0.0.1:5432/postgres. Each test gets its own
// database named email_api_test_<random>, dropped when the test ends; nothing
// else on the server is read or written. Without the variable the test is
// skipped, which is what happens in the Dockerfile gate (a build has no
// database). The test job in .github/workflows/deploy.yml gives one (a
// throwaway service container), and under GitHub Actions a missing variable
// fails the test instead, so CI can never pass by skipping these.
//
// S3 is an in-process stand-in that keeps objects in memory.
package testenv

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EnvDatabaseURL names the variable that turns the database-backed tests on.
const EnvDatabaseURL = "EMAIL_TEST_DATABASE_URL"

const dbPrefix = "email_api_test_"

// DatabaseURL returns the URL of a database that does not exist yet and is
// dropped when the test ends. Whoever opens it first creates it: inbox.OpenPG
// does, and so does CreateDatabase. The test is skipped when
// EMAIL_TEST_DATABASE_URL is not set.
func DatabaseURL(t testing.TB) string {
	t.Helper()
	base := strings.TrimSpace(os.Getenv(EnvDatabaseURL))
	if base == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal(EnvDatabaseURL + " is not set; the CI test job must provide a database")
		}
		t.Skip(EnvDatabaseURL + " is not set; skipping a test that needs Postgres")
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("%s: %v", EnvDatabaseURL, err)
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	name := dbPrefix + hex.EncodeToString(b)
	admin := *u
	if strings.Trim(admin.Path, "/") == "" {
		admin.Path = "/postgres"
	}
	target := *u
	target.Path = "/" + name
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, admin.String())
		if err != nil {
			t.Errorf("drop %s: %v", name, err)
			return
		}
		defer conn.Close(ctx)
		// The name is this test's own random one, never a caller's.
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	return target.String()
}

// CreateDatabase is DatabaseURL for code that expects the database to exist.
func CreateDatabase(t testing.TB) string {
	t.Helper()
	dsn := DatabaseURL(t)
	u, _ := url.Parse(dsn)
	name := strings.TrimPrefix(u.Path, "/")
	admin := *u
	admin.Path = "/postgres"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin.String())
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return dsn
}

// Pool opens a connection pool on a database from CreateDatabase. Two pools on
// one database stand for two processes.
func Pool(t testing.TB, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// S3 is an in-memory object store that answers the few S3 calls the inbox
// store makes (bucket check, put, get, delete). It checks no signatures.
type S3 struct {
	// Endpoint is host:port, the form minio.New takes.
	Endpoint string
	Bucket   string

	mu      sync.Mutex
	objects map[string][]byte
}

// NewS3 starts the stand-in with one empty bucket; it stops with the test.
func NewS3(t testing.TB, bucket string) *S3 {
	t.Helper()
	s := &S3{Bucket: bucket, objects: map[string][]byte{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.Endpoint = strings.TrimPrefix(srv.URL, "http://")
	return s
}

// Keys lists the stored object keys, sorted.
func (s *S3) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Has reports whether an object is stored under key.
func (s *S3) Has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[key]
	return ok
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, code)
}

func (s *S3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != s.Bucket {
		s3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if key == "" {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Has("location"):
			w.Header().Set("Content-Type", "application/xml")
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`)
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusOK)
		default:
			s3Error(w, http.StatusNotImplemented, "NotImplemented")
		}
		return
	}
	switch r.Method {
	case http.MethodPut:
		body, err := readBody(r)
		if err != nil {
			s3Error(w, http.StatusBadRequest, "IncompleteBody")
			return
		}
		s.mu.Lock()
		s.objects[key] = body
		s.mu.Unlock()
		w.Header().Set("ETag", `"0"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet, http.MethodHead:
		s.mu.Lock()
		body, ok := s.objects[key]
		s.mu.Unlock()
		if !ok {
			s3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"0"`)
		w.Header().Set("Last-Modified", time.Unix(0, 0).UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			w.Write(body)
		}
	case http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		s3Error(w, http.StatusNotImplemented, "NotImplemented")
	}
}

// readBody returns the object bytes of a PUT. Over plain HTTP the S3 client
// signs the body in chunks ("aws-chunked": a hex length and a signature before
// each piece, then a zero-length piece and optional trailers); that framing is
// removed here.
func readBody(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}
	br := bufio.NewReader(r.Body)
	var out []byte
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hexLen, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(hexLen, 16, 64)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if _, err := br.Discard(2); err != nil { // the CRLF after the piece
			return nil, err
		}
	}
}
