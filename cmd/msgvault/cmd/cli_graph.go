package cmd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/kit/lifecycle"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.uber.org/fx"
)

// The CLI graph is where a command gets its access to the archive. A command
// body asks for one of the call types below. fx builds only what that type
// needs, the body runs, and what was built is released, on every return path.
//
// A command calls withDaemon or withArchive after it has validated its
// arguments. Everything before that call runs before anything connects to,
// and therefore before anything starts, a daemon.

// daemonCall is a connection to the daemon that owns the archive: the
// configured remote, or the local daemon, which connecting starts when none
// is running.
type daemonCall struct {
	client *daemonclient.Client
	info   HTTPStoreInfo
}

// ingestStore is the archive database opened for writing by a command that
// adds messages, with the conversation policy writer active.
type ingestStore struct{ *store.Store }

// writableStore is the archive database opened for writing, with every
// startup migration applied.
type writableStore struct{ *store.Store }

// readOnlyStore is the archive database opened for reading. Its schema must
// be current.
type readOnlyStore struct{ *store.Store }

// initializedStore is an archive database that setup already created. It is
// opened without creating a file or changing the schema.
type initializedStore struct{ *store.Store }

var cliProviders = fx.Provide(
	provideDaemonCall,
	provideStore(openWritableStoreAndInitForIngestInvocation, func(s *store.Store) ingestStore { return ingestStore{s} }),
	provideStore(openWritableStoreAndInitForInvocation, func(s *store.Store) writableStore { return writableStore{s} }),
	provideStore(openReadOnlyStoreForInvocation, func(s *store.Store) readOnlyStore { return readOnlyStore{s} }),
	provideStore(openInitializedStoreForInvocation, func(s *store.Store) initializedStore { return initializedStore{s} }),
	// The part of the daemon connection one command uses. A command asks for
	// its own interface with withClient, and a test replaces that value.
	daemonView(func(c *daemonclient.Client) calendarEventsClient { return c }),
	daemonView(func(c *daemonclient.Client) meetingCommandClient { return c }),
	daemonView(func(c *daemonclient.Client) meetingDecisionClientBackend { return c }),
	daemonView(func(c *daemonclient.Client) meetingSuggestionClient { return c }),
	daemonView(func(c *daemonclient.Client) messageArchiveBackend { return c }),
	daemonView(func(c *daemonclient.Client) messageTagBackend { return c }),
	daemonView(func(c *daemonclient.Client) personFilesClient { return c }),
	provideCodexEnrollBackend,
	// The part of the open archive one command uses. A command asks for its
	// own interface with withArchive, and a test replaces that value.
	archiveView[initializedStore](func(s *store.Store) personTiersCommandStore { return s }),
	archiveView[writableStore](func(s *store.Store) personSweepCommandStore { return s }),
	archiveView[writableStore](func(s *store.Store) personProviderStore { return s }),
	providePersonProviderCheckStore,
)

// daemonView provides the daemon connection as the interface C, which names
// the calls one command makes.
func daemonView[C any](view func(*daemonclient.Client) C) func(daemonCall) C {
	return func(call daemonCall) C { return view(call.client) }
}

// archiveCall is one of the ways the archive database is opened.
type archiveCall interface {
	~struct{ *store.Store }
}

// archiveView provides the archive database opened the way S names as the
// interface V, which names the calls one command makes.
func archiveView[S archiveCall, V any](view func(*store.Store) V) func(S) V {
	return func(call S) V { return view(struct{ *store.Store }(call).Store) }
}

// cliGraphOverrides is the context key of options added after the providers.
// Tests use it to hand a command a value in place of a daemon connection or
// an open archive.
type cliGraphOverrides struct{}

// openError is the error that kept a call value from opening. It tells a
// failed open apart from the error of a command body.
type openError struct{ err error }

func (f *openError) Error() string { return f.err.Error() }
func (f *openError) Unwrap() error { return f.err }

// provideDaemonCall connects to the daemon. intent is the analytics cache
// build a daemon started by this connection should begin with.
func provideDaemonCall(ctx context.Context, intent startupCacheBuildIntent, lc fx.Lifecycle) (daemonCall, error) {
	client, info, err := openHTTPStoreWithStartupCacheIntent(ctx, intent)
	if err != nil {
		return daemonCall{}, &openError{err}
	}
	lc.Append(fx.StopHook(func() { _ = client.Close() }))
	return daemonCall{client: client, info: info}, nil
}

// provideStore returns the constructor of one way to open the archive
// database. The database is closed when the command body returns.
func provideStore[S any](
	open func(context.Context, *invocation) (*store.Store, func(), error), as func(*store.Store) S,
) func(context.Context, *invocation, fx.Lifecycle) (S, error) {
	return func(ctx context.Context, state *invocation, lc fx.Lifecycle) (S, error) {
		st, closeStore, err := open(ctx, state)
		if err != nil {
			var none S
			return none, &openError{err}
		}
		lc.Append(fx.StopHook(closeStore))
		return as(st), nil
	}
}

// callOption changes how one call is opened or reported.
type callOption func(*callSettings)

type callSettings struct {
	intent      startupCacheBuildIntent
	openErrorAs string
}

// openErrorf reports a failed open through format, which wraps the failure
// with %w. Without it the failure is returned as it is.
func openErrorf(format string) callOption {
	return func(s *callSettings) { s.openErrorAs = format }
}

// startingCacheBuild sets the analytics cache build a daemon started by the
// call should begin with.
func startingCacheBuild(intent startupCacheBuildIntent) callOption {
	return func(s *callSettings) { s.intent = intent }
}

// withDaemon runs body with a connection to the daemon and closes the
// connection when body returns. It returns the error that kept the
// connection from opening, or body's error.
func withDaemon(ctx context.Context, body func(context.Context, daemonCall) error, opts ...callOption) error {
	return runCall(ctx, nil, body, opts)
}

// withClient runs body with the daemon connection as the interface C, and
// closes the connection when body returns. It returns the error that kept
// the connection from opening, or body's error.
func withClient[C any](ctx context.Context, body func(context.Context, C) error, opts ...callOption) error {
	return runCall(ctx, nil, body, opts)
}

// withArchive runs body with the archive database opened the way S names,
// and closes the database when body returns. It returns the error that kept
// the database from opening, or body's error.
func withArchive[S any](ctx context.Context, state *invocation, body func(context.Context, S) error, opts ...callOption) error {
	return runCall(ctx, state, body, opts)
}

func runCall[P any](ctx context.Context, state *invocation, body func(context.Context, P) error, opts []callOption) error {
	var settings callSettings
	for _, opt := range opts {
		opt(&settings)
	}
	graph := []fx.Option{
		fx.Supply(fx.Annotate(ctx, fx.As(new(context.Context))), state, settings.intent),
		cliProviders,
	}
	if overrides, ok := ctx.Value(cliGraphOverrides{}).(fx.Option); ok {
		graph = append(graph, overrides)
	}
	err := lifecycle.OneShot(ctx, body, graph...)
	failure, failed := errors.AsType[*openError](err)
	switch {
	case !failed:
		return err //nolint:wrapcheck // the error is the command body's own
	case settings.openErrorAs != "":
		return fmt.Errorf(settings.openErrorAs, failure.err) //nolint:err113 // the caller's format wraps the failure
	default:
		return failure.err
	}
}
