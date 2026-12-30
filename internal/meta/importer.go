package meta

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store"
)

const DefaultMaxRequests = 1000

var errRequestBudget = errors.New("facebook request budget exhausted")

type ImportOptions struct {
	MaxRequests int
	Full        bool
}

type ImportSummary struct {
	MessagesProcessed int
	MessagesAdded     int
	MessagesUpdated   int
	Requests          int
	// ConversationsSkipped counts inbox conversations that were not archived
	// because they are not one-to-one chats with the inbox owner.
	ConversationsSkipped int
	Partial              bool
	AdMediaSkipped       int
}

type Importer struct {
	store     *store.Store
	api       API
	instagram string
	igAPI     instagramAPI
	adAccount string
	ads       *Client
}

func NewImporter(st *store.Store, api API) *Importer { return &Importer{store: st, api: api} }

func SourceIdentifier(app, page string) string { return "app:" + app + ":page:" + page }

func ParseSourceIdentifier(identifier string) (app, page string, ok bool) {
	parts := strings.Split(identifier, ":")
	if len(parts) != 4 || parts[0] != "app" || parts[2] != "page" || !ValidAccountID(parts[1]) || !ValidAccountID(parts[3]) {
		return "", "", false
	}
	return parts[1], parts[3], true
}

// Register verifies the supplied Page token before any archive write. This
// does not discover other assets or assert the app's permission grants.
func (imp *Importer) Register(ctx context.Context, app, page string) (*store.Source, error) {
	if !ValidAccountID(app) || !ValidAccountID(page) {
		return nil, errors.New("invalid Facebook app or Page ID")
	}
	identity, err := imp.api.VerifyPage(ctx, page)
	if err != nil {
		return nil, err
	}
	anchor, provenance := ActorIdentifier(app, page, page), "facebook_page_token"
	if imp.instagram != "" {
		account, err := imp.igAPI.LinkedInstagramAccount(ctx, page, imp.instagram)
		if err != nil {
			return nil, err
		}
		identity.Name = account.Username
		anchor, provenance = instagramActorIdentifier(app, page, imp.instagram, "ig_user", imp.instagram), "instagram_page_token"
	}
	return registerSource(ctx, imp.store, imp.sourceType(), imp.sourceIdentifier(app, page), anchor, provenance, identity.Name)
}

// registerSource records a verified account as a source and names it.
func registerSource(ctx context.Context, st *store.Store, sourceType, identifier, anchor, provenance, name string) (*store.Source, error) {
	source, err := st.GetOrCreateSourceContext(ctx, sourceType, identifier)
	if err != nil {
		return nil, err
	}
	source, execution, err := acquireSource(ctx, st, source.SourceType, source.Identifier)
	if err != nil {
		return nil, err
	}
	defer func() { _ = execution.Release() }()
	if err = st.AddAccountIdentityContext(ctx, source.ID, anchor, provenance); err != nil {
		return nil, err
	}
	if err = st.UpdateSourceDisplayNameContext(ctx, source.ID, name); err != nil {
		return nil, err
	}
	return st.GetSourceByIDContext(ctx, source.ID)
}

// acquireSource takes the source's execution lock and refuses a retired
// source. The caller releases the returned execution.
func acquireSource(ctx context.Context, st *store.Store, sourceType, identifier string) (*store.Source, *store.SyncExecution, error) {
	source, err := st.GetSourceByTypeAndIdentifier(ctx, sourceType, identifier)
	if err != nil {
		return nil, nil, err
	}
	execution, err := st.AcquireSyncExecutionContext(ctx, source.ID)
	if err != nil {
		return nil, nil, err
	}
	source, err = st.GetSourceByIDContext(ctx, source.ID)
	if err == nil && (source.HistoryOnly || source.MergedIntoSourceID != 0) {
		err = store.ErrSourceRetired
	}
	if err != nil {
		return nil, nil, errors.Join(err, execution.Release())
	}
	return source, execution, nil
}

// pollPages runs a polling sync of one cursor-paged edge, as tag and inbox
// sync do. page archives the page at after and returns the next cursor; an
// empty cursor ends the scan. The checkpoint holds that cursor, so a run that
// stops early resumes where it stopped, and a complete scan starts over.
func pollPages(ctx context.Context, st *store.Store, sourceType, identifier string, opts ImportOptions, page func(st *store.Store, source *store.Source, sum *ImportSummary, after string) (string, error)) (sum *ImportSummary, retErr error) {
	if opts.MaxRequests < 0 {
		return nil, errors.New("invalid import options")
	}
	source, execution, err := acquireSource(ctx, st, sourceType, identifier)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	after := ""
	if !opts.Full {
		if after, err = savedCheckpoint(ctx, st, source); err != nil {
			return nil, err
		}
	}
	syncID, err := execution.StartSyncContext(ctx, sourceType, "")
	if err != nil {
		return nil, err
	}
	scoped := st.ScopedToSync(source.ID, syncID)
	sum = &ImportSummary{}
	done := false
	checkpoint := func() *store.Checkpoint {
		return &store.Checkpoint{PageToken: after, MessagesAdded: int64(sum.MessagesAdded), MessagesUpdated: int64(sum.MessagesUpdated), MessagesProcessed: int64(sum.MessagesProcessed)}
	}
	defer func() {
		recovered := recover()
		if recovered != nil {
			retErr = store.ErrSyncPanicked
		}
		sum.Partial = retErr != nil || !done
		retErr = finishSync(ctx, st, source.ID, syncID, checkpoint(), sum.Partial, retErr)
		if recovered != nil {
			panic(recovered)
		}
	}()
	maximum := opts.MaxRequests
	if maximum == 0 {
		maximum = DefaultMaxRequests
	}
	for !done && sum.Requests < maximum {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		sum.Requests++
		next, err := page(scoped, source, sum, after)
		if apiErr, ok := errors.AsType[*APIError](err); ok && after != "" && apiErr.Status == 400 {
			// A 400 can also mean a missing permission, so say both.
			return sum, fmt.Errorf("continuation request failed; if the token and its permissions are valid, the saved position has expired: run this sync again with --full: %w", err)
		} else if err != nil {
			return sum, err
		}
		after, done = next, next == ""
		if err := scoped.UpdateSyncCheckpointContext(ctx, syncID, checkpoint()); err != nil {
			return sum, err
		}
	}
	return sum, nil
}

// finishSync records how a polling run ended. Only a complete run advances the
// source cursor; a failed or paused run keeps its checkpoint for the next run.
func finishSync(ctx context.Context, st *store.Store, sourceID, syncID int64, cp *store.Checkpoint, partial bool, runErr error) error {
	switch {
	case runErr != nil:
		if jobctx.ErrorAfterYield(ctx, runErr) != nil {
			cp.ErrorsCount = 1
		}
		return errors.Join(runErr, st.InterruptSyncWithCheckpoint(ctx, syncID, runErr, cp))
	case partial:
		return st.PauseSyncWithCheckpoint(ctx, syncID, cp)
	default:
		return st.ScopedToSync(sourceID, syncID).CompleteSyncAndUpdateSourceCursorContext(ctx, syncID, sourceID, cp.PageToken)
	}
}

type importRun struct {
	imp         *Importer
	app, page   string
	source      *store.Source
	state       *syncState
	sum         *ImportSummary
	maxRequests int
	syncID      int64
}

func (imp *Importer) Import(ctx context.Context, app, page string, opts ImportOptions) (sum *ImportSummary, retErr error) {
	if !ValidAccountID(app) || !ValidAccountID(page) || opts.MaxRequests < 0 {
		return nil, errors.New("invalid Facebook import options")
	}
	source, execution, err := acquireSource(ctx, imp.store, imp.sourceType(), imp.sourceIdentifier(app, page))
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	state, err := loadState(ctx, imp.store, source, opts.Full, imp.adAccount)
	if err != nil {
		return nil, err
	}
	syncID, err := execution.StartSyncContext(ctx, imp.sourceType(), "")
	if err != nil {
		return nil, err
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	sum = &ImportSummary{}
	maximum := opts.MaxRequests
	if maximum == 0 {
		maximum = DefaultMaxRequests
	}
	run := &importRun{imp: &scoped, app: app, page: page, source: source, state: state, sum: sum, maxRequests: maximum, syncID: syncID}
	defer func() {
		recovered := recover()
		if recovered != nil {
			retErr = store.ErrSyncPanicked
		}
		sum.Partial = retErr != nil || !state.complete()
		if checkpoint, err := run.checkpoint(); err != nil {
			retErr = errors.Join(retErr, err)
		} else {
			retErr = finishSync(ctx, imp.store, source.ID, syncID, checkpoint, sum.Partial, retErr)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()
	if err = run.dropDeletedFrames(ctx); err != nil {
		return sum, err
	}
	// Publish the inherited state before any new request, so a crash cannot
	// conceal a newer failed/paused checkpoint behind this run.
	if err = run.save(ctx); err != nil {
		return sum, err
	}
	if err = run.verify(ctx); errors.Is(err, errRequestBudget) {
		return sum, nil
	} else if err != nil {
		return sum, err
	}
	var errs []error
	// Collection attempts update continuation for the next run, not this order.
	edges := state.edges()
	start := slices.Index(edges, state.NextSurface)
	for offset := range edges {
		edge := edges[(start+offset)%len(edges)]
		if err = run.phase(ctx, edge); err != nil {
			if errors.Is(err, errRequestBudget) {
				break
			}
			errs = append(errs, fmt.Errorf("%s %s: %w", run.providerName(), edge, err))
			if ctx.Err() != nil {
				break
			}
		}
	}
	phaseErr := errors.Join(errs...)
	if jobctx.ErrorAfterYield(ctx, phaseErr) != nil {
		for _, edge := range edges {
			if state.Phases[edge].Done {
				state.Phases[edge].Rescan = true
			}
		}
	}
	return sum, phaseErr
}

// dropDeletedFrames removes saved traversal of comments deleted through
// msgvault since the checkpoint was saved: frames reading their replies and
// saved copies still waiting to be archived. Meta has no replies left to read
// there, so asking would fail on every run. The run holds the source lock, so
// no comment is deleted while it traverses.
func (r *importRun) dropDeletedFrames(ctx context.Context) error {
	deleted := func(id string) (bool, error) {
		return r.imp.store.MessageDeletedFromSourceContext(ctx, r.source.ID, id)
	}
	for _, p := range r.state.Phases {
		for i := range p.Stack {
			f := &p.Stack[i]
			if f.Parent != f.Root {
				gone, err := deleted(f.Parent)
				if err != nil {
					return err
				}
				if gone {
					// Each frame's comment was already taken from the frame
					// below, so cutting here loses only its own subtree.
					p.Stack = p.Stack[:i]
					break
				}
			}
			// A new slice keeps the saved list intact if a lookup fails.
			pending := make([]Object, 0, len(f.Pending))
			for _, child := range f.Pending {
				gone, err := deleted(child.ID)
				if err != nil {
					return err
				}
				if !gone {
					pending = append(pending, child)
				}
			}
			f.Pending = pending
		}
	}
	return nil
}

func (r *importRun) verify(ctx context.Context) error {
	reads := []func() error{func() error {
		_, err := r.imp.api.VerifyPage(ctx, r.page)
		return err
	}}
	if r.imp.instagram != "" {
		reads = append(reads, func() error {
			_, err := r.imp.igAPI.LinkedInstagramAccount(ctx, r.page, r.imp.instagram)
			return err
		})
	}
	for _, read := range reads {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.sum.Requests >= r.maxRequests {
			return errRequestBudget
		}
		r.sum.Requests++
		if err := read(); err != nil {
			return err
		}
	}
	return nil
}

func (r *importRun) checkpoint() (*store.Checkpoint, error) {
	data, err := json.Marshal(r.state)
	if err != nil {
		return nil, err
	}
	return &store.Checkpoint{PageToken: string(data), MessagesAdded: int64(r.sum.MessagesAdded), MessagesUpdated: int64(r.sum.MessagesUpdated), MessagesProcessed: int64(r.sum.MessagesProcessed)}, nil
}

func (r *importRun) save(ctx context.Context) error {
	cp, err := r.checkpoint()
	if err != nil {
		return err
	}
	return r.imp.store.UpdateSyncCheckpointContext(ctx, r.syncID, cp)
}

func (r *importRun) request(ctx context.Context, edge PostEdge, after string, read func() (ObjectPage, error)) (ObjectPage, error) {
	if err := ctx.Err(); err != nil {
		return ObjectPage{}, err
	}
	if r.sum.Requests >= r.maxRequests {
		return ObjectPage{}, errRequestBudget
	}
	r.sum.Requests++
	edges := r.state.edges()
	r.state.NextSurface = edges[(slices.Index(edges, edge)+1)%len(edges)]
	page, err := read()
	var apiErr *APIError
	if after != "" && errors.As(err, &apiErr) && apiErr.Status == 400 {
		return ObjectPage{}, fmt.Errorf("%s continuation request failed: %w", r.providerName(), err)
	}
	return page, err
}

func (r *importRun) phase(ctx context.Context, edge PostEdge) error {
	p := r.state.Phases[edge]
	for !p.Done {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(p.Stack) > 0 {
			if err := r.comments(ctx, p, edge); err != nil {
				return err
			}
		} else if len(p.Posts) > 0 {
			post, owned := p.Posts[0], true
			if edge == adCreativesEdge {
				var err error
				if post, owned, err = r.adMedia(ctx, post.ID); err != nil {
					return fmt.Errorf("%s ad media %q: %w", r.providerName(), p.Posts[0].ID, err)
				}
			}
			if owned {
				if err := r.persist(ctx, post, post.ID, "", edge); err != nil {
					return fmt.Errorf("%s post %q: %w", r.providerName(), post.ID, err)
				}
				p.Stack = append(p.Stack, commentFrame{Root: post.ID, Parent: post.ID})
			}
			p.Posts = p.Posts[1:]
		} else if p.Exhausted {
			p.Done = true
		} else {
			page, err := r.request(ctx, edge, p.After, func() (ObjectPage, error) { return r.readPosts(ctx, edge, p.After) })
			if err != nil {
				return err
			}
			p.Posts = page.Data
			p.After = page.After
			p.Exhausted = page.After == ""
		}
		if err := r.save(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *importRun) comments(ctx context.Context, p *phaseState, edge PostEdge) error {
	index := len(p.Stack) - 1
	f := &p.Stack[index]
	if !f.Loaded {
		page, err := r.request(ctx, edge, f.After, func() (ObjectPage, error) { return r.readComments(ctx, *f) })
		// The object can be deleted after it was listed or saved for a later
		// run. Asking again would fail on every run, so skip its replies; the
		// next full scan still reads any object that Meta lists.
		if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.objectMissing() {
			logging.FromContext(ctx).WarnContext(ctx, "skipping comments of an object missing from Meta", "object_id", f.Parent, "reason", apiErr.Error())
			p.Stack = p.Stack[:index]
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s comments for %q: %w", r.providerName(), f.Parent, err)
		}
		f.Pending, f.Next, f.Loaded = page.Data, page.After, true
		return nil
	}
	if len(f.Pending) > 0 {
		child := f.Pending[0]
		for _, ancestor := range p.Stack {
			if child.ID == ancestor.Parent {
				return fmt.Errorf("%s comment %q: cyclic Facebook reply traversal", r.providerName(), child.ID)
			}
		}
		if len(p.Stack) >= 128 {
			return fmt.Errorf("%s comment %q: facebook reply traversal exceeds bounded depth", r.providerName(), child.ID)
		}
		if err := r.persist(ctx, child, f.Root, f.Parent, edge); err != nil {
			return fmt.Errorf("%s comment %q: %w", r.providerName(), child.ID, err)
		}
		f.Pending = f.Pending[1:]
		p.Stack = append(p.Stack, commentFrame{Root: f.Root, Parent: child.ID})
	} else if f.Next != "" {
		f.After, f.Next, f.Loaded = f.Next, "", false
	} else {
		p.Stack = p.Stack[:index]
	}
	return nil
}
