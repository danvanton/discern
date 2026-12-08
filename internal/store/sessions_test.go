package store

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestSessions(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	a, b := []byte("token a hash"), []byte("token b hash")

	if _, ok, err := s.Session(ctx, a); ok || err != nil {
		t.Fatalf("unknown session: ok %v, err %v", ok, err)
	}
	if err := s.CreateSession(ctx, a, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if exp, ok, err := s.Session(ctx, a); !ok || err != nil || !exp.Equal(now.Add(time.Hour)) {
		t.Errorf("Session = %v, %v, %v; want it, expiring in an hour", exp, ok, err)
	}
	if err := s.ExtendSession(ctx, a, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if exp, _, _ := s.Session(ctx, a); !exp.Equal(now.Add(2 * time.Hour)) {
		t.Errorf("extended expiry = %v", exp)
	}

	// Expired: not a session, and the next sign-in forgets it.
	now = now.Add(2 * time.Hour)
	if _, ok, _ := s.Session(ctx, a); ok {
		t.Error("an expired session still counts")
	}
	if err := s.CreateSession(ctx, b, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	s.db.QueryRow(`SELECT count(*) FROM sessions`).Scan(&n)
	if n != 1 {
		t.Errorf("%d sessions saved; want the expired one forgotten", n)
	}

	if err := s.DeleteSession(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Session(ctx, b); ok {
		t.Error("a signed-out session still counts")
	}
}

func TestResetSessionsEndsEverySession(t *testing.T) {
	ctx := context.Background()
	s, _ := openTest(t)
	if salt, fp, err := s.LoginFingerprint(ctx); salt != nil || fp != nil || err != nil {
		t.Fatalf("fresh database: %v, %v, %v; want nothing", salt, fp, err)
	}
	s.CreateSession(ctx, []byte("a"), time.Now().Add(time.Hour))
	if err := s.ResetSessions(ctx, []byte("salt 1"), []byte("fp 1")); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Session(ctx, []byte("a")); ok {
		t.Error("a session outlived the reset")
	}
	s.ResetSessions(ctx, []byte("salt 2"), []byte("fp 2"))
	salt, fp, err := s.LoginFingerprint(ctx)
	if err != nil || !bytes.Equal(salt, []byte("salt 2")) || !bytes.Equal(fp, []byte("fp 2")) {
		t.Errorf("LoginFingerprint = %q, %q, %v; want the second", salt, fp, err)
	}
}
