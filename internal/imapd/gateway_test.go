package imapd

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
)

const testAddress = "owner@example.test"

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestLimiterBlocksAtMaxPerAddress(t *testing.T) {
	l := newLimiter(3, time.Minute)
	for i := 0; i < 2; i++ {
		l.fail("203.0.113.1")
	}
	if l.blocked("203.0.113.1") {
		t.Fatal("blocked after 2 failures with a limit of 3")
	}
	l.fail("203.0.113.1")
	if !l.blocked("203.0.113.1") {
		t.Fatal("not blocked after 3 failures with a limit of 3")
	}
	if l.blocked("203.0.113.2") {
		t.Fatal("one address's failures blocked another address")
	}
}

func TestLimiterForgetsAfterWindow(t *testing.T) {
	l := newLimiter(2, 50*time.Millisecond)
	l.fail("203.0.113.1")
	l.fail("203.0.113.1")
	if !l.blocked("203.0.113.1") {
		t.Fatal("not blocked at the limit")
	}
	time.Sleep(80 * time.Millisecond)
	if l.blocked("203.0.113.1") {
		t.Fatal("still blocked after the window passed")
	}
	l.mu.Lock()
	n := len(l.fails)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("expired failures were kept for %d addresses", n)
	}
}

// A login for any other username counts as a failure and never reaches the
// device store (g.dev is nil here: a lookup would panic). Ten of them block
// the address, as the gateway is configured in Main.
func TestAuthenticateWrongUsernameCountsTowardLockout(t *testing.T) {
	g := &Gateway{cfg: Config{Address: testAddress}, log: quietLog(), lim: newLimiter(10, 15*time.Minute)}
	const ip = "203.0.113.7"
	for i := 0; i < 10; i++ {
		if g.lim.blocked(ip) {
			t.Fatalf("blocked after only %d failures", i)
		}
		if _, err := g.authenticate(ip, "someone-else@example.test", "md_whatever"); !errors.Is(err, errAuth) {
			t.Fatalf("attempt %d: err = %v, want errAuth", i+1, err)
		}
	}
	if !g.lim.blocked(ip) {
		t.Fatal("not blocked after 10 failed logins")
	}
	// Blocked: refused before the username or the secret is looked at.
	if _, err := g.authenticate(ip, testAddress, "md_whatever"); !errors.Is(err, errAuth) {
		t.Fatalf("blocked address: err = %v, want errAuth", err)
	}
	if g.lim.blocked("203.0.113.8") {
		t.Fatal("another address was blocked too")
	}
}

func TestIPOf(t *testing.T) {
	if got := ipOf(nil); got != "" {
		t.Errorf("ipOf(nil) = %q", got)
	}
	// The limiter is keyed by address, not by address and port.
	if got := ipOf(&net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 50123}); got != "203.0.113.5" {
		t.Errorf("ipOf = %q, want 203.0.113.5", got)
	}
	if got := ipOf(&net.TCPAddr{IP: net.ParseIP("2001:db8::5"), Port: 50123}); got != "2001:db8::5" {
		t.Errorf("ipOf = %q, want 2001:db8::5", got)
	}
}

func TestInboxFlagMapping(t *testing.T) {
	// A stored row: read column plus extra flags, in whatever case Mail sent them.
	msg := inboxRow{id: "abc", uid: 7, read: true, tags: []string{`\Flagged`, "", "$Forwarded"}}.message([]byte("x"))
	for _, f := range []imap.Flag{imap.FlagSeen, imap.FlagFlagged, "$Forwarded"} {
		if _, ok := msg.flags[canonicalFlag(f)]; !ok {
			t.Errorf("flag %s missing from %v", f, msg.flagList())
		}
	}
	if len(msg.flags) != 3 {
		t.Errorf("flags = %v, want 3 (the empty one dropped)", msg.flagList())
	}
	// And back: \Seen goes to the read column, the rest to imap_flags.
	read, extra := inboxExtraFlags(msg)
	if !read || len(extra) != 2 {
		t.Errorf("read = %v, extra = %v; want true and 2 flags", read, extra)
	}
	for _, f := range extra {
		if f == string(canonicalFlag(imap.FlagSeen)) {
			t.Errorf(`\Seen was stored in imap_flags too: %v`, extra)
		}
	}
	unread := inboxRow{id: "abc", uid: 8}.message(nil)
	if read, extra := inboxExtraFlags(unread); read || extra == nil || len(extra) != 0 {
		t.Errorf("unread row: read = %v, extra = %#v; want false and an empty non-nil list", read, extra)
	}
}
