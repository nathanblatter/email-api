package maildev

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nathanblatter/email-api/internal/testenv"
)

func openStore(t *testing.T) (*Store, *pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := testenv.CreateDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s, err := Open(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	// Opening twice must be harmless: api and mailgw both do it at startup.
	if _, err := Open(ctx, pool); err != nil {
		t.Fatalf("second Open: %v", err)
	}
	return s, pool, ctx
}

// Name checks run before anything touches the database.
func TestCreateRejectsBadNames(t *testing.T) {
	s := &Store{}
	for _, name := range []string{"", "   ", strings.Repeat("x", 65)} {
		if _, _, err := s.Create(context.Background(), name); err == nil {
			t.Errorf("Create(%q) succeeded, want an error", name)
		}
	}
}

// A secret without the md_ prefix is refused without a database lookup.
func TestVerifyRejectsForeignSecretsWithoutLookup(t *testing.T) {
	s := &Store{}
	for _, secret := range []string{"", "hunter2", "MD_abc", " md_abc"} {
		if name, ok := s.Verify(context.Background(), secret); ok || name != "" {
			t.Errorf("Verify(%q) = %q, %v; want refused", secret, name, ok)
		}
	}
}

func TestMintVerifyRevoke(t *testing.T) {
	s, pool, ctx := openStore(t)

	id, secret, err := s.Create(ctx, "  Test Phone  ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "md_") || len(secret) < 40 {
		t.Fatalf("secret has the wrong shape (length %d)", len(secret))
	}
	id2, secret2, err := s.Create(ctx, "Test Laptop")
	if err != nil {
		t.Fatal(err)
	}
	if id == id2 || secret == secret2 {
		t.Fatal("two devices share an id or a secret")
	}

	// Only the hash is stored.
	var stored string
	if err := pool.QueryRow(ctx, `SELECT secret_hash FROM mail_devices WHERE id=$1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == secret || strings.Contains(stored, strings.TrimPrefix(secret, "md_")) {
		t.Fatal("the secret is stored in the clear")
	}
	if stored != hash(secret) {
		t.Fatal("stored value is not the SHA-256 of the secret")
	}

	// Never used yet.
	devs, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 2 {
		t.Fatalf("List returned %d devices, want 2", len(devs))
	}
	for _, d := range devs {
		if d.LastUsed != nil || d.Revoked {
			t.Fatalf("fresh device %s: last used %v, revoked %v", d.Name, d.LastUsed, d.Revoked)
		}
	}

	// The right secret names its device (the name was trimmed) and stamps last use.
	if name, ok := s.Verify(ctx, secret); !ok || name != "Test Phone" {
		t.Fatalf("Verify = %q, %v; want Test Phone, true", name, ok)
	}
	// A well-formed secret nobody was given is refused.
	if _, ok := s.Verify(ctx, secret+"x"); ok {
		t.Fatal("an unknown secret was accepted")
	}
	// The stored hash is not itself a credential.
	if _, ok := s.Verify(ctx, "md_"+stored); ok {
		t.Fatal("the stored hash was accepted as a secret")
	}
	devs, _ = s.List(ctx)
	for _, d := range devs {
		if (d.ID == id) != (d.LastUsed != nil) {
			t.Fatalf("device %s: last used %v after only %s was verified", d.ID, d.LastUsed, id)
		}
	}

	// Revoking one device kills its secret and leaves the other alone.
	if err := s.Revoke(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Verify(ctx, secret); ok {
		t.Fatal("a revoked secret was accepted")
	}
	if name, ok := s.Verify(ctx, secret2); !ok || name != "Test Laptop" {
		t.Fatalf("the other device stopped working: %q, %v", name, ok)
	}
	devs, _ = s.List(ctx)
	for _, d := range devs {
		if d.Revoked != (d.ID == id) {
			t.Fatalf("device %s: revoked = %v", d.ID, d.Revoked)
		}
	}

	// Revoking again, or an id that never existed, says so.
	if err := s.Revoke(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Revoke = %v, want ErrNotFound", err)
	}
	if err := s.Revoke(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Revoke of an unknown id = %v, want ErrNotFound", err)
	}
}
