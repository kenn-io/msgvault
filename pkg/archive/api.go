package archive

import (
	"context"
	"log/slog"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/operationlog"
)

// Store provides msgvault's archive storage operations.
type Store = store.Store

// Config is the existing msgvault configuration, supplied by the caller.
type Config = config.Config

// ServerOptions configures the complete msgvault API and its services.
type ServerOptions = api.ServerOptions

// Server exposes the API, handler, and shutdown lifecycle.
type Server = api.Server

// Operation identifies a registered API operation for caller access policy.
type Operation = api.Operation

// QueryEngine provides archive queries and aggregates.
type QueryEngine = query.Engine

// OperationHistory returns the archive's run history for
// ServerOptions.OperationHistoryReader.
func OperationHistory(st *Store) *operationlog.Log { return operationlog.New(st) }

// WithSourceScope restricts Handler reads to the supplied archive source IDs.
// It copies the IDs; nil and empty both authorize no sources. Requests without
// a scope keep their existing behavior. The caller owns authentication and
// keeps any authorization transaction open until ServeHTTP returns.
//
// Scoped handlers support message lists, full-text, vector, hybrid, and auto searches, message details,
// conversation windows, attachment metadata, the health probe, and the reads
// behind the CLI's list-accounts, stats, search, show-message, show-thread,
// and export-messages commands. Other operations are denied. ServerOptions.Store must be a native *Store. This is
// not an authorization wrapper for arbitrary Store or QueryEngine methods.
func WithSourceScope(ctx context.Context, sourceIDs []int64) context.Context {
	return sourcescope.WithSourceIDs(ctx, sourceIDs)
}

// NewServer constructs the API without starting a listener. It registers the
// same operations as the daemon; configured services determine availability.
// Use Handler for caller-owned HTTP policy or Router for daemon middleware.
// With agent access it also checks messages for sign-in codes in the background.
// Agents that may not see codes can only search messages that were checked, so
// the archive must be writable. Call Shutdown and drain requests before closing
// the underlying archive.
func NewServer(options ServerOptions) *Server {
	if options.Config == nil {
		options.Config = &Config{}
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	server := api.NewServerWithOptions(options)
	server.StartMessageCodeChecks()
	return server
}
