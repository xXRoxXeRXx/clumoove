package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStoreRefreshTokenRechecksLockedAccount(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows [][]driver.Value
		want error
	}{
		{"unchanged account", [][]driver.Value{{true, int64(3)}}, nil},
		{"credentials changed", [][]driver.Value{{true, int64(4)}}, ErrSessionCredentialsChanged},
		{"suspended", [][]driver.Value{{false, int64(3)}}, ErrSessionUserDisabled},
		{"suspended and credentials changed", [][]driver.Value{{false, int64(4)}}, ErrSessionCredentialsChanged},
		{"deleted", nil, ErrSessionCredentialsChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, d := openScriptedDB(t, scriptedRule{
				match:   "SELECT active, token_version FROM users WHERE id = $1 FOR UPDATE",
				columns: []string{"active", "token_version"},
				rows:    tc.rows,
			})

			err := NewAuthTokenStore(database).StoreRefreshToken(context.Background(), "hash", "user-1", 3, time.Now().Add(time.Hour), "Firefox")

			if !errors.Is(err, tc.want) {
				t.Fatalf("StoreRefreshToken() error = %v, want %v", err, tc.want)
			}
			want := "BEGIN,lock,ROLLBACK"
			if tc.want == nil {
				want = "BEGIN,lock,insert,COMMIT"
			}
			if got := strings.Join(summarizeRotationLog(d.log), ","); got != want {
				t.Fatalf("steps = %s, want %s", got, want)
			}
		})
	}
}
