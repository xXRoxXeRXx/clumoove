package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"time"

	"backend/internal/db"
)

const commandUsage = `Usage:
  api                    start the API server
  api reset-2fa <email>  turn off two-factor authentication for an account
`

// runCommand runs a one-off operator command instead of the server and returns
// the exit code. Unknown arguments are refused, so that a typo does not start a
// second server next to the running one.
func runCommand(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "reset-2fa" {
		fmt.Fprint(stderr, commandUsage)
		return 2
	}
	// There is no fallback to the default database as in the server: a command
	// must not report on another database than the one of this instance.
	databaseURL := getenv("DATABASE_URL")
	if databaseURL == "" {
		fmt.Fprintln(stderr, "DATABASE_URL is not set")
		return 1
	}
	database, err := sql.Open("postgres", databaseURL)
	if err != nil {
		fmt.Fprintf(stderr, "Could not open the database: %v\n", err)
		return 1
	}
	defer database.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Addresses are stored the way registration and login normalize them.
	email := strings.TrimSpace(strings.ToLower(args[1]))
	reset, err := db.ResetUserTOTP(ctx, database, email)
	if err != nil {
		fmt.Fprintf(stderr, "Could not turn off two-factor authentication: %v\n", err)
		return 1
	}
	if !reset {
		fmt.Fprintf(stderr, "No account with the address %s uses two-factor authentication\n", email)
		return 1
	}
	fmt.Fprintf(stdout, "Two-factor authentication is turned off for %s\n", email)
	return 0
}
