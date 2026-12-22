package imapd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/nathanblatter/email-api/internal/inbox"
	"github.com/nathanblatter/email-api/internal/maildev"
	"github.com/nathanblatter/email-api/internal/testenv"
)

// The tests in this file drive the gateway the way Apple Mail does, over real
// IMAP and SMTP connections, against a real Postgres database (see
// internal/testenv; skipped when EMAIL_TEST_DATABASE_URL is not set) and an
// in-memory object store. Plain TCP stands in for TLS and the PROXY header.

type testGateway struct {
	g      *Gateway
	pg     *inbox.PG
	s3     *testenv.S3
	api    *sendAPI
	secret string // a live device credential, device name "Test Phone"
	devID  string
	imap   string // listen addresses
	smtp   string
}

func newTestGateway(t *testing.T) *testGateway {
	t.Helper()
	dsn := testenv.DatabaseURL(t) // skips without a database
	s3 := testenv.NewS3(t, "inbox-test")
	api := newSendAPI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pg, err := inbox.OpenPG(ctx, inbox.PGConfig{DatabaseURL: dsn, MinIOEndpoint: s3.Endpoint,
		MinIOAccessKey: "test-access", MinIOSecretKey: "test-secret-key", Bucket: s3.Bucket})
	if err != nil {
		t.Fatalf("inbox store: %v", err)
	}
	t.Cleanup(pg.Close)

	// The same wiring as Main, minus certificates and listeners.
	cfg := Config{Address: testAddress, Hostname: "mail.example.test", SendURL: api.URL, SendKey: "test-gateway-key", MaxBytes: 1 << 20}
	g := &Gateway{cfg: cfg, log: quietLog(), lim: newLimiter(10, 15*time.Minute)}
	g.p = &persist{pool: pg.Pool(), inbox: pg, addr: cfg.Address, log: g.log}
	if err := g.p.migrate(ctx); err != nil {
		t.Fatalf("imap schema: %v", err)
	}
	// A restart runs the migration again on an already migrated database.
	if err := g.p.migrate(ctx); err != nil {
		t.Fatalf("imap schema, second run: %v", err)
	}
	if g.dev, err = maildev.Open(ctx, pg.Pool()); err != nil {
		t.Fatalf("mail devices: %v", err)
	}
	tg := &testGateway{g: g, pg: pg, s3: s3, api: api}
	if tg.devID, tg.secret, err = g.dev.Create(ctx, "Test Phone"); err != nil {
		t.Fatal(err)
	}
	return tg
}

// serve loads the mailboxes and starts both listeners. Call it after seeding
// whatever mail should already be there at startup.
func (tg *testGateway) serve(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := tg.g.load(ctx); err != nil {
		t.Fatalf("load mailboxes: %v", err)
	}
	imapLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	imapSrv := imapserver.New(&imapserver.Options{
		NewSession:   tg.g.newIMAPSession,
		Caps:         imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapIMAP4rev2: {}},
		InsecureAuth: true, // no TLS in the test
	})
	go imapSrv.Serve(imapLn)
	t.Cleanup(func() { imapSrv.Close() })
	tg.imap = imapLn.Addr().String()

	smtpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	smtpSrv := tg.g.newSMTPServer(nil)
	smtpSrv.AllowInsecureAuth = true // no TLS in the test
	go smtpSrv.Serve(smtpLn)
	t.Cleanup(func() { smtpSrv.Close() })
	tg.smtp = smtpLn.Addr().String()
}

func (tg *testGateway) deliver(t *testing.T, to, subject string) *inbox.Message {
	t.Helper()
	raw := []byte(fmt.Sprintf("From: Sender <sender@example.test>\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s@example.test>\r\nDate: Mon, 21 Dec 2026 10:00:00 -0700\r\n\r\nbody of %s\r\n",
		to, subject, strings.ReplaceAll(subject, " ", "-"), subject))
	parsed, err := inbox.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := ctxT()
	defer cancel()
	m, err := tg.pg.Save(ctx, parsed, "sender@example.test", to, raw)
	if err != nil {
		t.Fatalf("save %q: %v", subject, err)
	}
	return m
}

func (tg *testGateway) sync(t *testing.T) {
	t.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	if err := tg.g.syncInbox(ctx); err != nil {
		t.Fatalf("inbox sync: %v", err)
	}
}

func (tg *testGateway) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	ctx, cancel := ctxT()
	defer cancel()
	var n int
	if err := tg.pg.Pool().QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (tg *testGateway) inboxRowExists(t *testing.T, id string) bool {
	return tg.count(t, `SELECT count(*) FROM inbox_messages WHERE id=$1`, id) == 1
}

func (tg *testGateway) dial(t *testing.T) *imapclient.Client {
	t.Helper()
	c, err := imapclient.DialInsecure(tg.imap, nil)
	if err != nil {
		t.Fatalf("imap dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func (tg *testGateway) login(t *testing.T) *imapclient.Client {
	t.Helper()
	c := tg.dial(t)
	if err := c.Login(testAddress, tg.secret).Wait(); err != nil {
		t.Fatalf("imap login: %v", err)
	}
	return c
}

// listing is what a client sees in the selected mailbox: subject by UID.
func listing(t *testing.T, c *imapclient.Client, mailbox string) map[imap.UID]*imapclient.FetchMessageBuffer {
	t.Helper()
	sel, err := c.Select(mailbox, nil).Wait()
	if err != nil {
		t.Fatalf("select %s: %v", mailbox, err)
	}
	out := map[imap.UID]*imapclient.FetchMessageBuffer{}
	if sel.NumMessages == 0 {
		return out
	}
	var all imap.SeqSet
	all.AddRange(1, 0)
	msgs, err := c.Fetch(all, &imap.FetchOptions{UID: true, Flags: true, Envelope: true}).Collect()
	if err != nil {
		t.Fatalf("fetch %s: %v", mailbox, err)
	}
	for _, m := range msgs {
		out[m.UID] = m
	}
	if len(out) != int(sel.NumMessages) {
		t.Fatalf("%s: SELECT says %d messages, FETCH returned %d", mailbox, sel.NumMessages, len(out))
	}
	return out
}

func uidOf(t *testing.T, l map[imap.UID]*imapclient.FetchMessageBuffer, subject string) imap.UID {
	t.Helper()
	for uid, m := range l {
		if m.Envelope != nil && m.Envelope.Subject == subject {
			return uid
		}
	}
	t.Fatalf("no message with subject %q in the listing (%d messages)", subject, len(l))
	return 0
}

func hasFlag(m *imapclient.FetchMessageBuffer, flag imap.Flag) bool {
	for _, f := range m.Flags {
		if strings.EqualFold(string(f), string(flag)) {
			return true
		}
	}
	return false
}

// Login: only the account address with a live device credential gets in, a
// revoked device is out, and an address with ten failures is refused even
// with the right credential.
func TestGatewayLoginAndLockout(t *testing.T) {
	tg := newTestGateway(t)
	tg.serve(t)
	g := tg.g

	// Over the wire: wrong secret refused, right one accepted.
	c := tg.dial(t)
	if err := c.Login(testAddress, "md_not-a-real-secret").Wait(); err == nil {
		t.Fatal("IMAP login with a wrong secret succeeded")
	}
	// Refused logins get no mailbox access on that connection.
	if _, err := c.Select("INBOX", nil).Wait(); err == nil {
		t.Fatal("SELECT worked without a login")
	}
	if err := c.Login(testAddress, tg.secret).Wait(); err != nil {
		t.Fatalf("IMAP login with the device secret: %v", err)
	}

	// The rest goes through authenticate directly, with made-up client
	// addresses, so the failures above (from 127.0.0.1) do not interfere.
	if name, err := g.authenticate("198.51.100.1", "  OWNER@example.test ", tg.secret); err != nil || name != "Test Phone" {
		t.Fatalf("authenticate = %q, %v; want Test Phone", name, err)
	}
	// The right secret under another username is refused.
	if _, err := g.authenticate("198.51.100.1", "someone-else@example.test", tg.secret); !errors.Is(err, errAuth) {
		t.Fatalf("another username with a valid secret: %v, want errAuth", err)
	}

	// Ten failures from one address, then the right credential from it.
	const attacker = "198.51.100.66"
	for i := 0; i < 10; i++ {
		_, _ = g.authenticate(attacker, "someone-else@example.test", "md_guess")
	}
	if _, err := g.authenticate(attacker, testAddress, tg.secret); !errors.Is(err, errAuth) {
		t.Fatalf("blocked address with the right credential: %v, want errAuth", err)
	}
	// Everyone else is unaffected.
	if _, err := g.authenticate("198.51.100.2", testAddress, tg.secret); err != nil {
		t.Fatalf("another address was locked out too: %v", err)
	}

	// Revoked device: refused, and counted as a failure.
	ctx, cancel := ctxT()
	defer cancel()
	if err := g.dev.Revoke(ctx, tg.devID); err != nil {
		t.Fatal(err)
	}
	if _, err := g.authenticate("198.51.100.3", testAddress, tg.secret); !errors.Is(err, errAuth) {
		t.Fatalf("revoked device: %v, want errAuth", err)
	}
	g.lim.mu.Lock()
	n := len(g.lim.fails["198.51.100.3"])
	g.lim.mu.Unlock()
	if n != 1 {
		t.Fatalf("a refused secret recorded %d failures, want 1", n)
	}
}

// INBOX is the owned inbox for the account address only, and removing a
// message from it over IMAP (EXPUNGE, or Mail's move to Trash) deletes the
// inbox row and its stored objects, like the web inbox delete does.
func TestGatewayInboxExpungeDeletesInboxRow(t *testing.T) {
	tg := newTestGateway(t)
	first := tg.deliver(t, testAddress, "first")
	other := tg.deliver(t, "someone-else@example.test", "not mine")
	tg.serve(t)
	// These arrive while the gateway is running.
	second := tg.deliver(t, "Someone-Else@example.test, OWNER@example.test", "second")
	third := tg.deliver(t, testAddress, "third")
	tg.sync(t)

	c := tg.login(t)
	l := listing(t, c, "INBOX")
	if len(l) != 3 {
		t.Fatalf("INBOX has %d messages, want 3 (first, second, third; never the other address's)", len(l))
	}
	uid1, uid2, uid3 := uidOf(t, l, "first"), uidOf(t, l, "second"), uidOf(t, l, "third")
	if !(uid1 < uid2 && uid2 < uid3) {
		t.Fatalf("UIDs do not grow with arrival: %d, %d, %d", uid1, uid2, uid3)
	}

	// \Seen is the inbox's read column.
	if err := c.Store(imap.UIDSetNum(uid2), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagSeen, imap.FlagFlagged}}, nil).Close(); err != nil {
		t.Fatalf("store flags: %v", err)
	}
	if n := tg.count(t, `SELECT count(*) FROM inbox_messages WHERE id=$1 AND read AND imap_flags = ARRAY['\flagged']`, second.ID); n != 1 {
		t.Fatal(`\Seen and \Flagged over IMAP did not set read and imap_flags on the inbox row`)
	}

	// Marked \Deleted but not expunged: still there.
	if err := c.Store(imap.UIDSetNum(uid1), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}, nil).Close(); err != nil {
		t.Fatalf("store \\Deleted: %v", err)
	}
	if !tg.inboxRowExists(t, first.ID) {
		t.Fatal(`the inbox row was deleted by \Deleted alone, before EXPUNGE`)
	}
	if !tg.s3.Has(first.RawKey) {
		t.Fatal("the raw message was removed before EXPUNGE")
	}

	if err := c.Expunge().Close(); err != nil {
		t.Fatalf("expunge: %v", err)
	}
	if tg.inboxRowExists(t, first.ID) {
		t.Fatal("EXPUNGE from INBOX left the inbox row")
	}
	if tg.s3.Has(first.RawKey) {
		t.Fatal("EXPUNGE from INBOX left the raw message in the bucket")
	}
	for _, m := range []*inbox.Message{second, third, other} {
		if !tg.inboxRowExists(t, m.ID) || !tg.s3.Has(m.RawKey) {
			t.Fatalf("EXPUNGE removed a message that was not marked: %q", m.Subject)
		}
	}

	// Mail deletes by moving to Trash: the inbox row goes, a copy lands in Trash.
	if _, err := c.Move(imap.UIDSetNum(uid3), "Trash").Wait(); err != nil {
		t.Fatalf("move to Trash: %v", err)
	}
	if tg.inboxRowExists(t, third.ID) {
		t.Fatal("moving to Trash left the inbox row")
	}
	if n := tg.count(t, `SELECT count(*) FROM imap_messages WHERE folder='Trash' AND position('Subject: third' in convert_from(raw, 'UTF8')) > 0`); n != 1 {
		t.Fatalf("Trash holds %d copies of the moved message, want 1", n)
	}

	// A second connection sees the same INBOX, with the flags that were set.
	c2 := tg.login(t)
	l = listing(t, c2, "INBOX")
	if len(l) != 1 {
		t.Fatalf("INBOX has %d messages after the expunge and the move, want 1", len(l))
	}
	if m := l[uid2]; m == nil || !hasFlag(m, imap.FlagSeen) || !hasFlag(m, imap.FlagFlagged) {
		t.Fatalf("the remaining message lost its UID or flags: %+v", l)
	}
	if l := listing(t, c2, "Trash"); len(l) != 1 {
		t.Fatalf("Trash has %d messages, want 1", len(l))
	}

	// The other direction: a delete in the web inbox reaches IMAP on the next
	// sync, and deletes nothing else.
	ctx, cancel := ctxT()
	defer cancel()
	if err := tg.pg.Delete(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	tg.sync(t)
	if l := listing(t, c2, "INBOX"); len(l) != 0 {
		t.Fatalf("INBOX has %d messages after the web inbox delete, want 0", len(l))
	}
	if !tg.inboxRowExists(t, other.ID) {
		t.Fatal("the other address's message was deleted along the way")
	}
	if n := tg.count(t, `SELECT count(*) FROM inbox_messages`); n != 1 {
		t.Fatalf("%d inbox rows left, want only the other address's", n)
	}
}

// Folders other than INBOX live in imap_messages and survive a restart;
// the special ones cannot be deleted.
func TestGatewayFoldersPersist(t *testing.T) {
	tg := newTestGateway(t)
	kept := tg.deliver(t, testAddress, "kept")
	tg.serve(t)
	c := tg.login(t)

	sent := []byte("From: Owner <owner@example.test>\r\nTo: friend@example.test\r\nSubject: sent copy\r\n\r\nbody\r\n")
	app := c.Append("Sent", int64(len(sent)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	if _, err := app.Write(sent); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Wait(); err != nil {
		t.Fatalf("append to Sent: %v", err)
	}
	if err := c.Create("Receipts", nil).Wait(); err != nil {
		t.Fatalf("create folder: %v", err)
	}
	for _, name := range []string{"Sent", "Trash", "INBOX"} {
		if err := c.Delete(name).Wait(); err == nil {
			t.Fatalf("DELETE %s succeeded", name)
		}
	}
	// Appending to Sent stores a copy and sends nothing.
	if calls := tg.api.taken(); len(calls) != 0 {
		t.Fatalf("an IMAP APPEND called the send API %d times", len(calls))
	}

	// Restart: a second gateway loads the same database.
	ctx, cancel := ctxT()
	defer cancel()
	g2 := &Gateway{cfg: tg.g.cfg, log: quietLog(), lim: newLimiter(10, 15*time.Minute), p: tg.g.p, dev: tg.g.dev}
	if err := g2.load(ctx); err != nil {
		t.Fatalf("reload: %v", err)
	}
	for _, name := range []string{"INBOX", "Sent", "Drafts", "Trash", "Archive", "Junk", "Receipts"} {
		if _, err := g2.user.mailbox(name); err != nil {
			t.Errorf("after a restart %s is missing: %v", name, err)
		}
	}
	sentBox, _ := g2.user.mailbox("Sent")
	if len(sentBox.l) != 1 || !bytes.Equal(sentBox.l[0].buf, sent) {
		t.Fatalf("Sent after a restart: %d messages, or the bytes changed", len(sentBox.l))
	}
	if _, ok := sentBox.l[0].flags[canonicalFlag(imap.FlagSeen)]; !ok {
		t.Error(`the appended message lost \Seen across the restart`)
	}
	if len(g2.user.inbox.l) != 1 || g2.user.inbox.l[0].id != kept.ID {
		t.Fatalf("INBOX after a restart: %d messages", len(g2.user.inbox.l))
	}
}

// Submission over SMTP: a device login is required, the envelope sender must
// be the account address, and an accepted message is handed to POST /send/raw.
func TestGatewaySMTPSubmission(t *testing.T) {
	tg := newTestGateway(t)
	tg.serve(t)

	// No login.
	c, err := smtp.Dial(tg.smtp)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Mail(testAddress, nil); err == nil {
		t.Fatal("MAIL FROM was accepted without a login")
	}
	c.Close()

	c, err = smtp.Dial(tg.smtp)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Auth(sasl.NewPlainClient("", testAddress, tg.secret)); err != nil {
		t.Fatalf("AUTH PLAIN with the device secret: %v", err)
	}
	err = c.Mail("someone-else@example.test", nil)
	var se *smtp.SMTPError
	if !errors.As(err, &se) || se.Code != 553 {
		t.Fatalf("MAIL FROM another address: %v, want 553", err)
	}
	if err := c.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := c.SendMail(testAddress, []string{"friend@example.test"}, strings.NewReader(testMail)); err != nil {
		t.Fatalf("send as the account: %v", err)
	}
	calls := tg.api.taken()
	if len(calls) != 1 {
		t.Fatalf("the send API was called %d times, want 1", len(calls))
	}
	if calls[0].From != testAddress || len(calls[0].Recipients) != 1 || calls[0].Recipients[0] != "friend@example.test" || calls[0].Key != "test-gateway-key" {
		t.Fatalf("send API got from %q, recipients %v", calls[0].From, calls[0].Recipients)
	}
	if !bytes.Equal(bytes.TrimRight(calls[0].Raw, "\r\n"), bytes.TrimRight([]byte(testMail), "\r\n")) {
		t.Fatalf("the message changed on the way: %q", calls[0].Raw)
	}
}
