package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// GmailArchive maintains an already open archive. Credentials are resolved
// only after identifying the source and its configured OAuth application.
type GmailArchive struct {
	Store        *store.Store
	OpenClient   func(ctx context.Context, email string, source *store.Source) (gmail.API, error)
	Options      Options
	Logger       *slog.Logger
	RefreshCache func(ctx context.Context) error
}

// Repair resolves the target once. Its original identity guard travels all
// the way to the atomic replacement, even if the archive changes during OAuth.
func (a GmailArchive) Repair(ctx context.Context, request RepairRequest) (*RepairResult, error) {
	target, err := ResolveRepairTarget(ctx, a.Store, request)
	if err != nil {
		return nil, err
	}
	source, err := a.Store.GetSourceByIDContext(ctx, target.SourceID)
	if err != nil {
		return nil, err
	}
	client, err := a.OpenClient(ctx, source.Identifier, source)
	if err != nil {
		return nil, fmt.Errorf("open Gmail client for source %d: %w", source.ID, err)
	}
	defer func() { _ = client.Close() }()
	worker := New(client, a.Store, &a.Options)
	if a.Logger != nil {
		worker.WithLogger(a.Logger)
	}
	result, err := worker.repairTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if err := a.RefreshCache(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

// VerificationProgress reports the potentially long-running stages before
// they start. Integrity findings are available even if authentication fails.
type VerificationProgress interface {
	CheckingIntegrity(postgres bool) error
	IntegrityChecked(problems []string) error
	Sampling(summary Verification) error
}

// Verify checks the local database before contacting Gmail. A completed
// report accompanies integrity and unreadable-copy failures so callers can
// still present the findings in their requested format.
func (a GmailArchive) Verify(ctx context.Context, email string, sampleSize int, skipDBCheck bool, progress VerificationProgress) (*Verification, error) {
	var integrityOK *bool
	if !skipDBCheck {
		if err := progress.CheckingIntegrity(a.Store.IsPostgreSQL()); err != nil {
			return nil, err
		}
		if !a.Store.IsPostgreSQL() {
			problems, err := a.Store.IntegrityErrors(ctx)
			if err != nil {
				return nil, fmt.Errorf("integrity check failed: %w", err)
			}
			integrityOK = new(len(problems) == 0)
			if err := progress.IntegrityChecked(problems); err != nil {
				return nil, err
			}
		}
	}
	// The archive is keyed by the supplied identifier, which can differ
	// from the canonical address returned by the Gmail profile.
	source, err := a.Store.GetSourceByTypeAndIdentifier(ctx, sourceTypeGmail, email)
	if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
		return nil, fmt.Errorf("look up source for %s: %w", email, err)
	}
	client, err := a.OpenClient(ctx, email, source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	profile, err := client.GetProfile(ctx)
	if err != nil {
		return nil, fmt.Errorf("get Gmail profile: %w", err)
	}

	var archived, raw int64
	var ids []int64
	if source != nil {
		archived, err = a.Store.CountNativeMessagesForSource(ctx, source.ID)
		if err != nil {
			return nil, fmt.Errorf("count messages: %w", err)
		}
		raw, err = a.Store.CountMessagesWithRaw(ctx, source.ID)
		if err != nil {
			return nil, fmt.Errorf("count messages with raw: %w", err)
		}
		if archived > 0 && sampleSize > 0 {
			ids, err = a.Store.GetRandomMessageIDs(ctx, source.ID, int(min(int64(sampleSize), archived)))
			if err != nil {
				return nil, fmt.Errorf("get sample IDs: %w", err)
			}
		}
	}
	result := newVerification(profile.EmailAddress, source != nil, integrityOK, profile.MessagesTotal, archived, raw)
	result.SampleSize = len(ids)
	if err := progress.Sampling(result); err != nil {
		return nil, err
	}
	unreadable := result.checkSamples(ctx, a.Store, ids)
	switch {
	case integrityOK != nil && !*integrityOK:
		return &result, errors.New("database integrity check failed")
	case unreadable > 0:
		checked := result.SampleVerified + result.SampleErrors
		if checked == 1 {
			return &result, errors.New("1 checked message has no readable stored copy")
		}
		verb := "have"
		if unreadable == 1 {
			verb = "has"
		}
		return &result, fmt.Errorf("%d of %d checked messages %s no readable stored copy", unreadable, checked, verb)
	}
	return &result, nil
}

func (v *Verification) checkSamples(ctx context.Context, st *store.Store, ids []int64) int {
	// Missing and unreadable copies take priority over parse failures in
	// the bounded detail list. Malformed MIME alone does not fail the run.
	const maxDetails = 5
	var malformed []string
	unreadable := 0
	for _, id := range ids {
		data, err := st.GetMessageRawContext(ctx, id)
		if ctx.Err() != nil {
			v.SampleInterrupted = true
			break
		}
		var problem string
		switch {
		case errors.Is(err, sql.ErrNoRows):
			problem = "missing raw MIME"
		case err != nil:
			problem = fmt.Sprintf("db error (%v)", err)
		case len(data) == 0:
			problem = "empty raw MIME"
		default:
			if _, err := mime.Parse(data); err != nil {
				v.SampleErrors++
				if len(malformed) < maxDetails {
					malformed = append(malformed, fmt.Sprintf("msg %d: corrupt MIME (%v)", id, err))
				}
			} else {
				v.SampleVerified++
			}
			continue
		}
		unreadable++
		v.SampleErrors++
		if len(v.Details) < maxDetails {
			v.Details = append(v.Details, fmt.Sprintf("msg %d: %s", id, problem))
		}
	}
	v.Details = append(v.Details, malformed[:min(len(malformed), maxDetails-len(v.Details))]...)
	return unreadable
}

// Verification is the machine-readable form of a verify run, emitted when
// --json is set. Difference is gmailTotal-archived: a positive value means
// Gmail reports more messages than the archive holds; a negative value means
// the archive holds more than Gmail's profile total reports. Gmail's profile
// total and the archive policy are not guaranteed to cover identical message
// sets, so the delta is reported as a signed number rather than as "missing".
type Verification struct {
	Email                    string `json:"email"`
	ArchiveAccountFound      bool   `json:"archive_account_found"`
	DatabaseIntegrityChecked bool   `json:"database_integrity_checked"`
	DatabaseIntegrityOK      *bool  `json:"database_integrity_ok,omitzero"`

	GmailMessagesTotal int64   `json:"gmail_messages_total"`
	ArchivedMessages   int64   `json:"archived_messages"`
	Difference         int64   `json:"difference"`
	RawMIMEMessages    int64   `json:"raw_mime_messages"`
	RawMIMECoveragePct float64 `json:"raw_mime_coverage_percent"`

	SampleSize        int      `json:"sample_size"`
	SampleVerified    int      `json:"sample_verified"`
	SampleErrors      int      `json:"sample_errors"`
	SampleInterrupted bool     `json:"sample_interrupted"`
	Details           []string `json:"-"`
}

// newVerification assembles the machine-readable summary from the counts
// gathered during a run. It is separated from the Gmail/database plumbing so
// the difference and coverage math can be unit-tested without network or
// database access.
func newVerification(email string, archiveAccountFound bool, integrityOK *bool, gmailTotal, archived, withRaw int64) Verification {
	rawPct := float64(0)
	if archived > 0 {
		rawPct = float64(withRaw) / float64(archived) * 100
	}
	return Verification{
		Email:                    email,
		ArchiveAccountFound:      archiveAccountFound,
		DatabaseIntegrityChecked: integrityOK != nil,
		DatabaseIntegrityOK:      integrityOK,
		GmailMessagesTotal:       gmailTotal,
		ArchivedMessages:         archived,
		Difference:               gmailTotal - archived,
		RawMIMEMessages:          withRaw,
		RawMIMECoveragePct:       rawPct,
	}
}
