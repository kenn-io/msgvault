package syncerr

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Recovered turns a provider panic into an error, so the sync run ends and
// releases its source while the daemon keeps running. Call it with recover()
// in a deferred function that runs before the run's outcome is recorded. The
// error leaves out the panic value, which can hold provider data.
func Recovered(recovered any, err *error) bool {
	if recovered == nil {
		return false
	}
	slog.Error("source sync panicked", "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
	*err = errors.New("unexpected internal failure")
	return true
}
