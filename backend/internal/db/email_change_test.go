package db

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func createTestUser(t *testing.T, db *sql.DB, email string) string {
	t.Helper()
	var id string
	if err := db.QueryRow(`INSERT INTO fixture.users (email) VALUES ($1) RETURNING id`, email).Scan(&id); err != nil {
		t.Fatalf("create user %q: %v", email, err)
	}
	return id
}

// insertChangeToken stores a change whose current-address token is hash and whose
// new-address token is hash + "-new".
func insertChangeToken(t *testing.T, db *sql.DB, hash, userID, newEmail string, expiresAt time.Time) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO email_change_tokens (token_hash, new_token_hash, user_id, new_email, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		hash, hash+"-new", userID, newEmail, expiresAt,
	)
	if err != nil {
		t.Fatalf("insert token %q: %v", hash, err)
	}
}

// claimPending confirms one link and requires that the change stays pending.
func claimPending(t *testing.T, db *sql.DB, hash string) {
	t.Helper()
	change, err := claimEmailChangeToken(db, context.Background(), hash)
	if err != nil {
		t.Fatalf("confirm %q: %v", hash, err)
	}
	if change.Completed {
		t.Fatalf("confirming only %q completed the change", hash)
	}
}

func userEmail(t *testing.T, db *sql.DB, userID string) string {
	t.Helper()
	var email string
	if err := db.QueryRow(`SELECT email FROM users WHERE id = $1`, userID).Scan(&email); err != nil {
		t.Fatalf("get email: %v", err)
	}
	return email
}

func tokenUsed(t *testing.T, db *sql.DB, hash string) bool {
	t.Helper()
	var used bool
	err := db.QueryRow(`SELECT used FROM email_change_tokens WHERE token_hash = $1`, hash).Scan(&used)
	if err == sql.ErrNoRows {
		return false
	}
	if err != nil {
		t.Fatalf("get token used: %v", err)
	}
	return used
}

func TestClaimEmailChangeToken(t *testing.T) {
	db := newTestDatabase(t)

	t.Run("valid claim updates email and invalidates refresh tokens", func(t *testing.T) {
		uid := createTestUser(t, db, "old@example.com")
		// Pre-existing session that must be wiped on email change.
		_, err := db.Exec(`INSERT INTO refresh_tokens (token_hash, user_id, expires_at) VALUES ($1, $2, NOW() + INTERVAL '1 hour')`, "rt-old", uid)
		if err != nil {
			t.Fatalf("insert refresh token: %v", err)
		}
		insertChangeToken(t, db, "tok-valid", uid, "new@example.com", time.Now().Add(4*time.Hour))

		claimPending(t, db, "tok-valid")
		change, err := claimEmailChangeToken(db, context.Background(), "tok-valid-new")
		if err != nil {
			t.Fatalf("expected success, got error: %v", err)
		}
		if want := (EmailChangeConfirmation{UserID: uid, NewEmail: "new@example.com", Completed: true}); change != want {
			t.Errorf("change = %+v, want %+v", change, want)
		}
		if email := userEmail(t, db, uid); email != "new@example.com" {
			t.Errorf("user email = %q, want %q", email, "new@example.com")
		}
		if !tokenUsed(t, db, "tok-valid") {
			t.Error("token should be marked used")
		}
		var rtCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, uid).Scan(&rtCount); err != nil {
			t.Fatalf("count refresh tokens: %v", err)
		}
		if rtCount != 0 {
			t.Errorf("expected refresh tokens to be deleted, got %d", rtCount)
		}
	})

	for _, hash := range []string{"tok-single", "tok-single-new"} {
		t.Run("one address alone never completes the change: "+hash, func(t *testing.T) {
			uid := createTestUser(t, db, hash+"@example.com")
			insertChangeToken(t, db, "tok-single", uid, "single-new@example.com", time.Now().Add(4*time.Hour))
			t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id = $1`, uid) })
			if _, err := db.Exec(`INSERT INTO refresh_tokens (token_hash, user_id, expires_at) VALUES ($1, $2, NOW() + INTERVAL '1 hour')`, "rt-"+hash, uid); err != nil {
				t.Fatalf("insert refresh token: %v", err)
			}

			claimPending(t, db, hash)
			claimPending(t, db, hash)

			if email := userEmail(t, db, uid); email != hash+"@example.com" {
				t.Errorf("email changed after one confirmation: %q", email)
			}
			var sessions int
			if err := db.QueryRow(`SELECT COUNT(*) FROM refresh_tokens WHERE user_id = $1`, uid).Scan(&sessions); err != nil {
				t.Fatalf("count refresh tokens: %v", err)
			}
			if sessions != 1 {
				t.Errorf("sessions = %d, want the existing one kept", sessions)
			}
		})
	}

	t.Run("new address may confirm first", func(t *testing.T) {
		uid := createTestUser(t, db, "order@example.com")
		insertChangeToken(t, db, "tok-order", uid, "order-new@example.com", time.Now().Add(4*time.Hour))
		claimPending(t, db, "tok-order-new")
		if change, err := claimEmailChangeToken(db, context.Background(), "tok-order"); err != nil || !change.Completed {
			t.Fatalf("change = %+v, err = %v, want completed", change, err)
		}
	})

	t.Run("simultaneous confirmations complete the change exactly once", func(t *testing.T) {
		uid := createTestUser(t, db, "race@example.com")
		insertChangeToken(t, db, "tok-race", uid, "race-new@example.com", time.Now().Add(4*time.Hour))
		type result struct {
			change EmailChangeConfirmation
			err    error
		}
		results := make(chan result, 2)
		for _, hash := range []string{"tok-race", "tok-race-new"} {
			go func(hash string) {
				change, err := claimEmailChangeToken(db, context.Background(), hash)
				results <- result{change, err}
			}(hash)
		}
		completed := 0
		for range 2 {
			r := <-results
			if r.err != nil {
				t.Errorf("claim: %v", r.err)
			}
			if r.change.Completed {
				completed++
			}
		}
		if completed != 1 {
			t.Errorf("completed %d times, want once", completed)
		}
		if email := userEmail(t, db, uid); email != "race-new@example.com" {
			t.Errorf("email = %q, want the new address", email)
		}
	})

	t.Run("request without a new-address token cannot be confirmed", func(t *testing.T) {
		uid := createTestUser(t, db, "legacy@example.com")
		if _, err := db.Exec(`INSERT INTO email_change_tokens (token_hash, user_id, new_email, expires_at) VALUES ('tok-legacy', $1, 'legacy-new@example.com', NOW() + INTERVAL '1 hour')`, uid); err != nil {
			t.Fatalf("insert legacy token: %v", err)
		}
		if _, err := claimEmailChangeToken(db, context.Background(), "tok-legacy"); err != sql.ErrNoRows {
			t.Fatalf("expected sql.ErrNoRows, got %v", err)
		}
	})

	t.Run("expired token returns ErrNoRows", func(t *testing.T) {
		uid := createTestUser(t, db, "expired-user@example.com")
		insertChangeToken(t, db, "tok-expired", uid, "fresh@example.com", time.Now().Add(-1*time.Hour))

		_, err := claimEmailChangeToken(db, context.Background(), "tok-expired")
		if err != sql.ErrNoRows {
			t.Fatalf("expected sql.ErrNoRows, got %v", err)
		}
		if email := userEmail(t, db, uid); email != "expired-user@example.com" {
			t.Errorf("email changed despite expired token: %q", email)
		}
	})

	t.Run("reused token returns ErrNoRows and does not change email again", func(t *testing.T) {
		uid := createTestUser(t, db, "reuse-user@example.com")
		insertChangeToken(t, db, "tok-reuse", uid, "reuse-new@example.com", time.Now().Add(4*time.Hour))

		claimPending(t, db, "tok-reuse-new")
		if _, err := claimEmailChangeToken(db, context.Background(), "tok-reuse"); err != nil {
			t.Fatalf("completing claim failed: %v", err)
		}

		// Second attempt with the same (now used) token.
		_, err := claimEmailChangeToken(db, context.Background(), "tok-reuse")
		if err != sql.ErrNoRows {
			t.Fatalf("expected sql.ErrNoRows on reuse, got %v", err)
		}
		if email := userEmail(t, db, uid); email != "reuse-new@example.com" {
			t.Errorf("email unexpectedly changed on reuse: %q", email)
		}
	})

	t.Run("email already taken returns ErrEmailTaken and leaves token reusable", func(t *testing.T) {
		owner := createTestUser(t, db, "owner@example.com")
		// A second user already holding the target address.
		createTestUser(t, db, "taken@example.com")
		insertChangeToken(t, db, "tok-taken", owner, "taken@example.com", time.Now().Add(4*time.Hour))

		_, err := claimEmailChangeToken(db, context.Background(), "tok-taken")
		if err == nil {
			t.Fatal("expected ErrEmailTaken, got nil")
		}
		if err != ErrEmailTaken {
			t.Fatalf("expected ErrEmailTaken, got %v", err)
		}
		// The token must NOT be consumed, so the user can retry with another address.
		if tokenUsed(t, db, "tok-taken") {
			t.Error("token must remain unused when email is taken")
		}
		if email := userEmail(t, db, owner); email != "owner@example.com" {
			t.Errorf("owner email changed despite conflict: %q", email)
		}
	})

	t.Run("unknown token returns ErrNoRows", func(t *testing.T) {
		if _, err := claimEmailChangeToken(db, context.Background(), "tok-does-not-exist"); err != sql.ErrNoRows {
			t.Fatalf("expected sql.ErrNoRows, got %v", err)
		}
	})
}

func TestCreateEmailChangeToken_ReplacesPriorOpenToken(t *testing.T) {
	db := newTestDatabase(t)

	uid := createTestUser(t, db, "single@example.com")
	insertChangeToken(t, db, "tok-first", uid, "a@example.com", time.Now().Add(4*time.Hour))
	if err := createEmailChangeToken(db, "tok-second", "tok-second-new", uid, "b@example.com", time.Now().Add(4*time.Hour)); err != nil {
		t.Fatalf("createEmailChangeToken: %v", err)
	}

	var firstUsed, secondExists bool
	_ = db.QueryRow(`SELECT COALESCE(used, FALSE) FROM email_change_tokens WHERE token_hash = $1`, "tok-first").Scan(&firstUsed)
	err := db.QueryRow(`SELECT TRUE FROM email_change_tokens WHERE token_hash = $1`, "tok-second").Scan(&secondExists)
	if err != nil && err != sql.ErrNoRows {
		t.Fatalf("check second token: %v", err)
	}
	if firstUsed {
		t.Error("first token should have been removed, not just marked used")
	}
	if !secondExists {
		t.Error("second token should exist")
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM email_change_tokens WHERE user_id = $1`, uid).Scan(&count); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if count != 1 {
		t.Errorf("expected exactly one open token per user, got %d", count)
	}
}
