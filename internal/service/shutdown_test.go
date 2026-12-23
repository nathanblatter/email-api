package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

// stopSender signals shutdown in the middle of its first delivery.
type stopSender struct {
	fakeSender
	signal context.CancelFunc
}

func (s *stopSender) Send(ctx context.Context, from string, rcpts []string, raw []byte) error {
	s.signal()
	time.Sleep(50 * time.Millisecond)
	if err := ctx.Err(); err != nil {
		return err // what the SES client does with a cancelled context
	}
	return s.fakeSender.Send(ctx, from, rcpts, raw)
}

func TestShutdownFinishesOneQueuedDeliveryAndStartsNoOther(t *testing.T) {
	svc, snd, _, _ := setup(t, 100)
	snd.setFail(errors.New("relay down"))
	for _, to := range []string{"a@example.org", "b@example.org"} {
		if r, err := svc.Send(context.Background(), msg(to)); err != nil || r.Status != "queued" {
			t.Fatalf("queue %s: %+v %v", to, r, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := &stopSender{signal: cancel}
	svc.sender = stopping

	done := make(chan struct{})
	go func() { defer close(done); svc.RunRetries(ctx, time.Millisecond) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunRetries did not return after shutdown")
	}
	if len(stopping.sent) != 1 {
		t.Fatalf("sent %v, want the delivery in progress and no other", stopping.sent)
	}
	q, err := svc.Queue()
	if err != nil || len(q) != 1 || q[0].Attempts != 1 {
		t.Fatalf("queue after shutdown: %+v %v, want the other message untouched", q, err)
	}
	// A manual pass still running at shutdown stops the same way.
	if d, rem, _ := svc.RetryOnce(context.Background()); d != 0 || rem != 1 || len(stopping.sent) != 1 {
		t.Fatalf("manual pass during shutdown: delivered %d, remaining %d, sent %v", d, rem, stopping.sent)
	}
}
