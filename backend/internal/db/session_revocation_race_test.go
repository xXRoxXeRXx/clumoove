package db

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// A refresh that overlaps an operation that ends all sessions must not leave a
// session behind, whichever of them comes first, and must not deadlock with it.
func TestRevokingSessionsBeatsConcurrentRotation(t *testing.T) {
	const email = "owner@example.test"
	revocations := map[string]func(*sql.DB) error{
		"password change": func(database *sql.DB) error {
			_, err := NewUserStore(database).UpdateUserPassword(testUserUUID, "new-hash", 0)
			return err
		},
		"password reset": func(database *sql.DB) error {
			_, err := NewAuthTokenStore(database).ClaimPasswordResetToken(context.Background(), "reset", "new-hash")
			return err
		},
		"2FA reset": func(database *sql.DB) error {
			_, err := ResetUserTOTP(context.Background(), database, email)
			return err
		},
	}
	for name, revoke := range revocations {
		for _, rotateFirst := range []bool{true, false} {
			order := "revocation first"
			if rotateFirst {
				order = "rotation first"
			}
			t.Run(name+", "+order, func(t *testing.T) {
				database := newTestDatabaseWithUser(t)
				expires := time.Now().Add(time.Hour)
				for _, stmt := range []string{
					`UPDATE users SET totp_enabled = TRUE WHERE id = $1`,
					`INSERT INTO refresh_tokens (token_hash, user_id, expires_at) VALUES ('old', $1, NOW() + INTERVAL '1 hour')`,
					`INSERT INTO password_reset_tokens (token_hash, user_id, expires_at) VALUES ('reset', $1, NOW() + INTERVAL '1 hour')`,
				} {
					if _, err := database.Exec(stmt, testUserUUID); err != nil {
						t.Fatal(err)
					}
				}

				// Holding the token row stops both operations halfway.
				blocker, err := database.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = blocker.Rollback() }()
				if _, err := blocker.Exec(`SELECT 1 FROM refresh_tokens WHERE token_hash = 'old' FOR UPDATE`); err != nil {
					t.Fatal(err)
				}

				rotated, revoked := make(chan error, 1), make(chan error, 1)
				rotate := func() {
					_, _, err := NewAuthTokenStore(database).RotateRefreshToken(context.Background(), "old", "new", expires)
					rotated <- err
				}
				first, second := rotate, func() { revoked <- revoke(database) }
				if !rotateFirst {
					first, second = second, first
				}
				go first()
				waitForLockWaiters(t, database, 1)
				go second()
				waitForLockWaiters(t, database, 2)
				if err := blocker.Rollback(); err != nil {
					t.Fatal(err)
				}

				if err := <-rotated; err != nil {
					t.Errorf("rotation: %v", err)
				}
				if err := <-revoked; err != nil {
					t.Errorf("revocation: %v", err)
				}
				var sessions int
				if err := database.QueryRow(`SELECT COUNT(*) FROM refresh_tokens`).Scan(&sessions); err != nil {
					t.Fatal(err)
				}
				if sessions != 0 {
					t.Errorf("%d sessions survived", sessions)
				}
			})
		}
	}
}

func waitForLockWaiters(t *testing.T, database *sql.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := database.QueryRow(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d blocked statements", want)
}
