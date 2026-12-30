package processor

import "errors"

// databaseOutageMessage is stored on a task that waits for its retry because our
// own database was not available.
const databaseOutageMessage = "Database temporarily unavailable; task scheduled for retry"

// databaseError marks an error of our own database. A lost connection looks the
// same there as at a cloud provider, but it says nothing about the providers.
// Every store error that can end a task has to be marked.
type databaseError struct{ err error }

func (e *databaseError) Error() string { return e.err.Error() }
func (e *databaseError) Unwrap() error { return e.err }

func markDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	return &databaseError{err}
}

// isDatabaseError reports whether err comes from our own storage, directly or
// while an OAuth token was refreshed.
func isDatabaseError(err error) bool {
	var dbErr *databaseError
	return errors.As(err, &dbErr) || refreshFailedInDatabase(err)
}
