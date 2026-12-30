// Package repaircmd implements offline repairs of archived messages.
package repaircmd

import (
	"context"
	"log/slog"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// Commands binds repair flags for the client proxy or a daemon operation.
type Commands struct {
	IsSubprocess    func() bool
	Proxy           func(*cobra.Command, []string) error
	CheckIdentifier func(*cobra.Command, []string) error
	Local           func(*cobra.Command) (Runtime, error)
	Now             func() time.Time
}

// Runtime supplies the archive and write policy for a single invocation.
type Runtime struct {
	Store        *store.Store
	Config       *config.Config
	Logger       *slog.Logger
	OpenWritable func(context.Context) (*store.Store, func(), error)
	Refresh      func(context.Context) error
}
