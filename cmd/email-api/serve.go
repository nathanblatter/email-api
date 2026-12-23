package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// drainLimit is how long shutdown waits for work already under way. It covers
// one send at its slowest: reaching the relay (mail.DialTimeout) and the SMTP
// session (mail.SendTimeout), 70 s together, then the page to the phone (15 s),
// the idempotency key and the ledger row. It must stay below the api service's
// stop_grace_period in docker-compose.yml, after which Docker kills the
// process. A long batch or a very large upload can still outlast it.
const drainLimit = 110 * time.Second

type endpoint struct {
	name string
	srv  *http.Server
	ln   net.Listener
}

// serve runs the endpoints until ctx ends, then stops accepting connections
// and returns once every request in flight and the background work have
// finished. An error means a server failed, or work was still running at limit.
func serve(ctx context.Context, log *slog.Logger, limit time.Duration, background <-chan struct{}, eps ...endpoint) error {
	failed := make(chan error, len(eps))
	for _, ep := range eps {
		go func() {
			if err := ep.srv.Serve(ep.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("%s server: %w", ep.name, err)
			}
		}()
	}
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	start := time.Now()
	log.Info("shutting down; finishing work in flight", "limit", limit)
	dctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	drained := make(chan error, len(eps))
	for _, ep := range eps {
		go func() {
			err := ep.srv.Shutdown(dctx)
			if err != nil {
				err = fmt.Errorf("%s requests cut off: %w", ep.name, err)
			}
			drained <- err
		}()
	}
	var err error
	for range eps {
		err = errors.Join(err, <-drained)
	}
	select {
	case <-background:
	case <-dctx.Done():
		err = errors.Join(err, errors.New("queued delivery cut off"))
	}
	if err == nil {
		log.Info("shutdown complete", "took", time.Since(start).Round(time.Millisecond))
	}
	return err
}

// endStreams ends GET requests to an MCP handler when shutdown begins. They are
// clients' idle event streams, held open for as long as the client lives, and
// would otherwise make every shutdown last the full limit. Tool calls are POSTs
// and are left to finish.
func endStreams(shutdown context.Context, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(shutdown, cancel)()
			r = r.WithContext(ctx)
		}
		h.ServeHTTP(w, r)
	})
}
