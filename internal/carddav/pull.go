package carddav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/vcard"
)

var (
	ErrTruncatedSnapshot  = errors.New("CardDAV snapshot was truncated")
	ErrSyncTokenCycle     = errors.New("CardDAV sync token continuation cycle")
	ErrIncompleteMultiget = errors.New("CardDAV multiget response was incomplete")
	ErrGroupCard          = errors.New("CardDAV resource is a contact group, not a person")
)

const (
	maxSyncPages   = 100
	multigetBatch  = 100
	maxSyncMembers = 50_000
)

type Service struct {
	connectionName                   string
	connectionGeneration             int64
	conflictOperationMappingReadHook func()
	store                            *store.Store
	repo                             *carddavrepo.Repository
	remote                           Remote
}

func NewService(st *store.Store, client *Client) *Service {
	if client == nil {
		return NewRemoteService(st, nil)
	}
	return NewRemoteService(st, &davRemote{client: client})
}

type SyncOptions struct {
	Full    bool
	Trigger carddavrepo.SyncTrigger
	// OnRunStarted lets an aggregate caller attribute this exact lease without
	// racing a later sync when reading history. It runs before network work.
	OnRunStarted func(int64)
}

type SyncResult struct {
	Books            int                     `json:"books"`
	Created          int                     `json:"created"`
	Updated          int                     `json:"updated"`
	Removed          int                     `json:"removed"`
	BindingConflicts *int                    `json:"binding_conflicts,omitempty" doc:"CardDAV binding conflicts archive-wide at this run."`
	Status           string                  `json:"status,omitempty" enum:"succeeded,partial,failed"`
	Connections      []ConnectionSyncOutcome `json:"connections,omitempty"`
}

type ConnectionSyncOutcome struct {
	Connection   string `json:"connection"`
	AccountID    int64  `json:"account_id,omitzero"`
	RunID        *int64 `json:"run_id,omitempty"`
	Status       string `json:"status" enum:"succeeded,partial,failed"`
	Books        int    `json:"books"`
	Created      int    `json:"created"`
	Updated      int    `json:"updated"`
	Removed      int    `json:"removed"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// Sync fetches complete network plans before entering the store's fenced
// apply transaction. A stale plan is re-fetched once; a second stale result is
// returned rather than retried blindly.
//
// The run row is finished in a deferred call so that a panic escaping the
// pull still records a terminal state. Otherwise the row would stay running
// and every later sync would be refused as active until the daemon restarts.
func (s *Service) Sync(ctx context.Context, options SyncOptions) (result SyncResult, err error) {
	if s == nil || s.store == nil || s.remote == nil {
		return SyncResult{}, errors.New("CardDAV service is not configured")
	}
	trigger := options.Trigger
	if trigger == "" {
		trigger = carddavrepo.SyncTriggerManual
	}
	accountID, err := s.scopedAccountID(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	run, err := s.repo.StartSyncRun(ctx, carddavrepo.SyncRunStart{
		AccountID: accountID,
		Trigger:   trigger,
		Full:      options.Full,
	})
	if err != nil {
		return SyncResult{}, err
	}
	defer func() {
		syncErr := err
		recovered := recover()
		if recovered != nil {
			syncErr = fmt.Errorf("CardDAV sync panicked: %v", recovered)
		}
		_, finishErr := s.repo.FinishSyncRun(
			context.WithoutCancel(ctx), run.ID, cardDAVSyncRunFinish(result, syncErr),
		)
		if recovered != nil {
			panic(recovered)
		}
		err = errors.Join(publicCardDAVSyncError(syncErr), finishErr)
	}()
	if options.OnRunStarted != nil {
		options.OnRunStarted(run.ID)
	}
	result, err = s.sync(ctx, options)
	previewCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if preview, previewErr := s.store.ReconcileCardDAVParticipantBindingsContext(previewCtx, store.CardDAVParticipantBindingOptions{DryRun: true}); previewErr == nil {
		result.BindingConflicts = &preview.Conflicts
	}
	return result, err
}

func (s *Service) sync(ctx context.Context, options SyncOptions) (SyncResult, error) {
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout())
	defer cancel()
	if err := s.checkRetry(operationCtx); err != nil {
		return SyncResult{}, err
	}
	// Resolve ambiguous publication outcomes before interpreting remote changes.
	// Otherwise a successful write whose response timed out can be misclassified
	// as an edit/edit conflict by the pull that follows.
	recovered, err := s.recoverPendingPublications(operationCtx)
	if err != nil {
		return SyncResult{}, err
	}
	var failures []error
	_, budgetBytes := s.remote.Limits()
	budget := &Budget{remaining: budgetBytes}
	var total SyncResult
	books, err := s.scopedBooks(operationCtx)
	if err != nil {
		return total, err
	}
	var pulledTarget carddavrecord.AddressBook
	for _, initial := range books {
		if !initial.IsSubscribed && !initial.IsLookupSource {
			continue
		}
		applied, err := s.syncBook(operationCtx, initial.ID, options, budget)
		if err != nil {
			bookErr := fmt.Errorf("sync CardDAV address book %d: %w", initial.ID, err)
			if isGlobalSyncFailure(operationCtx, err) {
				return total, errors.Join(append(failures, bookErr)...)
			}
			failures = append(failures, bookErr)
			continue
		}
		if applied == nil {
			continue
		}
		if initial.IsWriteTarget && initial.IsSubscribed && initial.PublishPolicy == "all" {
			pulledTarget = initial
		}
		total.Books++
		total.Created += applied.Created
		total.Updated += applied.Updated
		total.Removed += applied.Removed
	}
	if err := s.reconcilePublications(operationCtx, recovered); err != nil {
		failures = append(failures, err)
		if isGlobalSyncFailure(operationCtx, err) {
			return total, errors.Join(failures...)
		}
	}
	if _, err := s.repo.SweepResolvedConflicts(operationCtx, time.Now()); err != nil {
		failures = append(failures, err)
	}
	if pulledTarget.ID != 0 {
		if err := s.publishByPolicy(ctx, pulledTarget); err != nil {
			failures = append(failures, err)
			if isGlobalSyncFailure(ctx, err) {
				return total, errors.Join(failures...)
			}
		}
	}
	return total, errors.Join(failures...)
}

type cardDAVSyncError struct {
	cause   error
	message string
}

func (e *cardDAVSyncError) Error() string { return e.message }
func (e *cardDAVSyncError) Unwrap() error { return e.cause }

func publicCardDAVSyncError(err error) error {
	if err == nil {
		return nil
	}
	_, message := cardDAVSyncPublicFailure(err)
	return &cardDAVSyncError{cause: err, message: message}
}

func cardDAVSyncRunFinish(result SyncResult, err error) carddavrepo.SyncRunFinish {
	finish := carddavrepo.SyncRunFinish{
		State:   carddavrepo.SyncRunSucceeded,
		Books:   int64(result.Books),
		Created: int64(result.Created),
		Updated: int64(result.Updated),
		Removed: int64(result.Removed),
	}
	if result.BindingConflicts != nil {
		bindingConflicts := int64(*result.BindingConflicts)
		finish.BindingConflicts = &bindingConflicts
	}
	if err == nil {
		return finish
	}
	finish.State = carddavrepo.SyncRunFailed
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		finish.State = carddavrepo.SyncRunCancelled
	} else if result.Books > 0 || result.Created > 0 || result.Updated > 0 || result.Removed > 0 {
		finish.State = carddavrepo.SyncRunPartial
	}
	finish.ErrorCode, finish.ErrorMessage = cardDAVSyncPublicFailure(err)
	return finish
}

func cardDAVSyncPublicFailure(err error) (string, string) {
	if errors.Is(err, ErrICloudReconnectRequired) {
		return "upstream_failed", ErrICloudReconnectRequired.Error()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "cancelled", "CardDAV sync was cancelled."
	}
	if errors.Is(err, ErrGoogleAuthorizationRequired) {
		return "google_authorization_required", "Google Contacts authorization is required. Check the selected OAuth app's client settings. Connect Google in CardDAV account settings."
	}
	if errors.Is(err, ErrMicrosoftAuthorizationRequired) {
		return "microsoft_authorization_required", "Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection."
	}
	if errors.Is(err, carddavrecord.ErrRetryAfter) {
		return "retry_after", "CardDAV sync is temporarily paused."
	}
	if errors.Is(err, ErrMicrosoftContactTooLarge) {
		return "microsoft_contact_too_large", operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message
	}
	if status, ok := errors.AsType[*StatusError](err); ok {
		if status.RetryAfter > 0 {
			return "retry_after", "CardDAV sync is temporarily paused."
		}
		switch status.StatusCode {
		case http.StatusUnauthorized:
			return "authentication_failed", "CardDAV authentication failed."
		case http.StatusTooManyRequests:
			return "retry_after", "CardDAV sync is temporarily paused."
		default:
			return "upstream_failed", "CardDAV server request failed."
		}
	}
	if errors.Is(err, ErrOperationLimit) || errors.Is(err, ErrResponseLimit) {
		return "safety_limit", "CardDAV sync exceeded its safety limits."
	}
	return "sync_failed", "CardDAV sync failed."
}

func isGlobalSyncFailure(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrOperationLimit) || errors.Is(err, carddavrecord.ErrRetryAfter) || errors.Is(err, ErrGoogleAuthorizationRequired) ||
		errors.Is(err, ErrMicrosoftAuthorizationRequired) || errors.Is(err, ErrGoogleTokenUnavailable) ||
		errors.Is(err, ErrMicrosoftTokenUnavailable) {
		return true
	}
	var status *StatusError
	return errors.As(err, &status) &&
		(status.StatusCode == http.StatusUnauthorized || status.StatusCode == http.StatusTooManyRequests || status.RetryAfter > 0)
}

func (s *Service) syncBook(
	ctx context.Context, bookID int64, options SyncOptions, budget *Budget,
) (*store.CardDAVApplyResult, error) {
	state := &bookSyncState{}
	for attempt := range 2 {
		account, err := s.scopedAccount(ctx)
		if err != nil {
			return nil, err
		}
		if account == nil {
			return nil, carddavrecord.ErrStalePlan
		}
		books, err := s.scopedBooks(ctx)
		if err != nil {
			return nil, err
		}
		book, ok := findCardDAVBook(books, bookID)
		if !ok {
			return nil, carddavrecord.ErrStalePlan
		}
		if !book.IsSubscribed && !book.IsLookupSource {
			return nil, nil //nolint:nilnil // A deliberately ignored book produces no apply result and no error.
		}
		plan, err := s.fetchBookPlan(ctx, *account, book, options, budget, state)
		if err != nil {
			return nil, err
		}
		if err := s.prepareSyncConflicts(ctx, book, &plan); err != nil {
			return nil, err
		}
		applied, err := s.store.ApplyCardDAVSyncPlanContext(ctx, plan)
		if err == nil {
			return applied, nil
		}
		if !errors.Is(err, carddavrecord.ErrStalePlan) || attempt == 1 {
			return nil, err
		}
	}
	return nil, carddavrecord.ErrStalePlan
}

type bookSyncState struct {
	invalidTokenReconciled bool
}

func findCardDAVBook(books []carddavrecord.AddressBook, id int64) (carddavrecord.AddressBook, bool) {
	for _, book := range books {
		if book.ID == id {
			return book, true
		}
	}
	return carddavrecord.AddressBook{}, false
}

func (s *Service) fetchBookPlan(
	ctx context.Context, account carddavrecord.Account, book carddavrecord.AddressBook,
	options SyncOptions, budget *Budget, state *bookSyncState,
) (carddavrecord.SyncPlan, error) {
	base := carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision,
	}
	token := book.SyncToken
	if options.Full || book.NeedsFullReconcile {
		token = ""
	}
	plan, err := s.fetchPlan(ctx, book, token, budget, state)
	if err != nil {
		return carddavrecord.SyncPlan{}, err
	}
	plan.AddressBookID = base.AddressBookID
	plan.ConnectionGeneration = base.ConnectionGeneration
	plan.SyncRevision = base.SyncRevision
	plan.CompletesFullReconcile = options.Full || book.NeedsFullReconcile
	return plan, nil
}

func (s *Service) fetchPlan(
	ctx context.Context, book carddavrecord.AddressBook, token string,
	budget *Budget, state *bookSyncState,
) (carddavrecord.SyncPlan, error) {
	pull := func(token string) (carddavrecord.SyncPlan, error) {
		var plan carddavrecord.SyncPlan
		err := s.gate(ctx, func(ctx context.Context) error {
			var err error
			plan, err = s.remote.Pull(ctx, book, token, budget)
			return err
		})
		return plan, err
	}
	plan, err := pull(token)
	if errors.Is(err, ErrInvalidSyncToken) && token != "" && !state.invalidTokenReconciled {
		state.invalidTokenReconciled = true
		return pull("")
	}
	return plan, err
}

func parseRemoteResource(href, etag string, body []byte) (carddavrecord.RemoteResource, error) {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return carddavrecord.RemoteResource{}, fmt.Errorf("parse remote CardDAV vCard: %w", err)
	}
	// Check the parsed properties before projecting any contact fields. A
	// group can have a display name and even share an email with a member.
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		switch strings.ToUpper(property.Name) {
		case "KIND", "X-ADDRESSBOOKSERVER-KIND":
			decoded, err := vcard.DecodeLegacyRawValue(property)
			if err != nil {
				return carddavrecord.RemoteResource{}, fmt.Errorf("decode CardDAV %s: %w", property.Name, err)
			}
			property.RawValue = decoded
			value, err := vcard.PropertyValue(envelope.RenderMetadata.StoredVersion, property)
			if err != nil {
				return carddavrecord.RemoteResource{}, fmt.Errorf("decode CardDAV %s: %w", property.Name, err)
			}
			if strings.EqualFold(strings.TrimSpace(value), "group") {
				return carddavrecord.RemoteResource{}, ErrGroupCard
			}
		}
	}
	semanticHash, err := SemanticHash(body)
	if err != nil {
		return carddavrecord.RemoteResource{}, err
	}
	resource := carddavrecord.RemoteResource{
		Href: href, RemoteETag: etag, RemoteBody: append([]byte(nil), body...),
		SemanticHash: semanticHash,
	}
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		switch strings.ToUpper(property.Name) {
		case "UID":
			if resource.RemoteUID == "" {
				resource.RemoteUID = strings.TrimSpace(property.RawValue)
			}
		case "FN":
			if resource.DisplayName == "" {
				value, err := vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, property)
				if err != nil {
					return carddavrecord.RemoteResource{}, fmt.Errorf("decode CardDAV FN: %w", err)
				}
				resource.DisplayName = strings.TrimSpace(value)
			}
		case "EMAIL", "TEL":
			// Matching sees the same decoded address participant binding does;
			// an undecodable legacy value cannot support a match.
			decoded, err := vcard.DecodeLegacyRawValue(property)
			if err != nil {
				continue
			}
			property.RawValue = decoded
			value, uri, err := vcard.ContactPointValue(envelope.RenderMetadata.StoredVersion, property)
			if err != nil {
				continue
			}
			if value != "" {
				if strings.EqualFold(property.Name, "EMAIL") {
					resource.Emails = append(resource.Emails, value)
				} else {
					if uri != "" {
						value = uri
					}
					resource.Phones = append(resource.Phones, value)
				}
			}
		}
	}
	if resource.DisplayName == "" {
		resource.DisplayName = envelope.FallbackFullName()
	}
	return resource, nil
}

// SyncCollectionBody builds the RFC 6578 level-1 incremental request.
func SyncCollectionBody(token string) ([]byte, error) {
	var body bytes.Buffer
	encoder := xml.NewEncoder(&body)
	root := xml.StartElement{Name: xml.Name{Space: davNamespace, Local: "sync-collection"}}
	if err := encoder.EncodeToken(root); err != nil {
		return nil, fmt.Errorf("encode CardDAV sync root: %w", err)
	}
	fields := []struct {
		name, text string
	}{{"sync-token", token}, {"sync-level", "1"}}
	for _, value := range fields {
		start := xml.StartElement{Name: xml.Name{Space: davNamespace, Local: value.name}}
		if err := encoder.EncodeToken(start); err != nil {
			return nil, fmt.Errorf("encode CardDAV sync field %s: %w", value.name, err)
		}
		if err := encoder.EncodeToken(xml.CharData(value.text)); err != nil {
			return nil, fmt.Errorf("encode CardDAV sync value %s: %w", value.name, err)
		}
		if err := encoder.EncodeToken(start.End()); err != nil {
			return nil, fmt.Errorf("close CardDAV sync field %s: %w", value.name, err)
		}
	}
	prop := xml.StartElement{Name: xml.Name{Space: davNamespace, Local: "prop"}}
	if err := encoder.EncodeToken(prop); err != nil {
		return nil, fmt.Errorf("encode CardDAV sync properties: %w", err)
	}
	if err := encodeEmptyElement(encoder, xml.Name{Space: davNamespace, Local: "getetag"}); err != nil {
		return nil, err
	}
	if err := encoder.EncodeToken(prop.End()); err != nil {
		return nil, fmt.Errorf("close CardDAV sync properties: %w", err)
	}
	if err := encoder.EncodeToken(root.End()); err != nil {
		return nil, fmt.Errorf("close CardDAV sync root: %w", err)
	}
	if err := encoder.Flush(); err != nil {
		return nil, fmt.Errorf("flush CardDAV sync XML: %w", err)
	}
	return body.Bytes(), nil
}
