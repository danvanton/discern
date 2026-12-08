package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Sign-in sessions (decision D86). A session is known by the SHA-256 of its
// token; the token itself is never stored.

// CreateSession saves a new session, and forgets the ones that have expired.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, expires time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, ms(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
		tokenHash, ms(now), ms(expires)); err != nil {
		return err
	}
	return tx.Commit()
}

// Session returns when a session expires, if it exists and hasn't expired.
func (s *Store) Session(ctx context.Context, tokenHash []byte) (time.Time, bool, error) {
	var expires int64
	err := s.db.QueryRowContext(ctx, `SELECT expires_at FROM sessions WHERE token_hash = ?`, tokenHash).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if expires <= ms(s.now()) {
		return time.Time{}, false, nil
	}
	return fromMs(expires), true, nil
}

// ExtendSession moves a session's expiry (D87).
func (s *Store) ExtendSession(ctx context.Context, tokenHash []byte, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET expires_at = ? WHERE token_hash = ?`, ms(expires), tokenHash)
	return err
}

// DeleteSession ends a session: signing out.
func (s *Store) DeleteSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// LoginFingerprint returns the saved fingerprint of the login, with its
// salt; both are nil if none was saved yet.
func (s *Store) LoginFingerprint(ctx context.Context) (salt, fingerprint []byte, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT salt, fingerprint FROM login WHERE id = 1`).Scan(&salt, &fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	return salt, fingerprint, err
}

// ResetSessions ends every session and saves a new login fingerprint, in
// one transaction: the login changed.
func (s *Store) ResetSessions(ctx context.Context, salt, fingerprint []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO login (id, salt, fingerprint) VALUES (1, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET salt = excluded.salt, fingerprint = excluded.fingerprint`,
		salt, fingerprint); err != nil {
		return err
	}
	return tx.Commit()
}
