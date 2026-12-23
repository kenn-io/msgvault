package messageimport

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/store"
)

type (
	Status = apiimport.Status
	Result = apiimport.Result
	Hooks  = apiimport.Hooks
)

const (
	StatusCreated = apiimport.StatusCreated
	StatusUpdated = apiimport.StatusUpdated
)

var ErrUnavailable = apiimport.ErrUnavailable

type Importer struct {
	base *apiimport.Importer
}

func NewImporter(s *store.Store, hooks Hooks) *Importer {
	return &Importer{base: apiimport.NewImporter(s, "message import", hooks)}
}

// WithLogger sets the logger used for best-effort post-import work.
func (i *Importer) WithLogger(logger *slog.Logger) *Importer {
	i.base.WithLogger(logger)
	return i
}

// Import stores one message. source.identifier and message.external_id
// identify it: a retry or a replacement updates the same archived message.
func (i *Importer) Import(ctx context.Context, req Request) (Result, error) {
	if i == nil || !i.base.Available() {
		return Result{}, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	normalized, err := req.Normalize()
	if err != nil {
		return Result{}, err
	}
	snapshot, err := BuildSnapshot(normalized)
	if err != nil {
		return Result{}, err
	}
	// A newly confirmed address also re-attributes this source's earlier
	// messages, including the one being retried, so an unchanged retry needs
	// no rewrite to pick it up.
	return i.base.Import(ctx, apiimport.Item{
		Source: apiimport.Source{
			Type:         SourceType,
			Identifier:   snapshot.SourceIdentifier,
			DisplayName:  snapshot.SourceDisplayName,
			AccountEmail: snapshot.AccountEmail,
		},
		SourceMessageID: snapshot.SourceMessageID,
		Unchanged: func(ctx context.Context, st *store.Store, sourceID int64) (int64, bool, error) {
			existing, err := st.MessageMetadataBatch(ctx, sourceID, []string{snapshot.SourceMessageID})
			if err != nil {
				return 0, false, fmt.Errorf("lookup existing message: %w", err)
			}
			prior, ok := existing[snapshot.SourceMessageID]
			if ok && storedMatches(ctx, st, prior, snapshot) {
				return prior.ID, true, recomputeStats(ctx, st, prior.ID, 0)
			}
			return prior.ID, false, nil
		},
		Write: func(ctx context.Context, st *store.Store, sourceID int64) (apiimport.Write, error) {
			return persist(ctx, st, sourceID, snapshot)
		},
	})
}

// persist writes the snapshot unless the archive already holds the same
// evidence, then refreshes the stats of the message's conversation and, when
// a replacement moved it, of the conversation it left. An unchanged retry
// still refreshes them, which repairs a write interrupted before its stats.
func persist(ctx context.Context, st *store.Store, sourceID int64, snapshot Snapshot) (apiimport.Write, error) {
	existing, err := st.MessageMetadataBatch(ctx, sourceID, []string{snapshot.SourceMessageID})
	if err != nil {
		return apiimport.Write{}, fmt.Errorf("lookup existing message: %w", err)
	}
	prior, existed := existing[snapshot.SourceMessageID]
	if existed && storedMatches(ctx, st, prior, snapshot) {
		write := apiimport.Write{MessageID: prior.ID}
		return write, recomputeStats(ctx, st, prior.ID, 0)
	}
	var priorConversationID int64
	if existed {
		ref, err := st.MessageConversation(ctx, prior.ID)
		if err != nil {
			return apiimport.Write{}, fmt.Errorf("lookup existing message conversation: %w", err)
		}
		priorConversationID = ref.ConversationID
	}

	senderID, err := resolveSender(ctx, st, sourceID, snapshot)
	if err != nil {
		return apiimport.Write{}, err
	}
	messageID, err := st.PersistMessageContext(ctx, persistData(sourceID, snapshot, senderID))
	if err != nil {
		return apiimport.Write{}, fmt.Errorf("persist message: %w", err)
	}
	write := apiimport.Write{MessageID: messageID, Created: !existed, Changed: true}
	// The write has committed. Only this call knows the conversation a
	// replacement left, so a canceled request must not skip its refresh.
	return write, recomputeStats(context.WithoutCancel(ctx), st, messageID, priorConversationID)
}

// persistData is the stored form of one imported message.
func persistData(sourceID int64, snapshot Snapshot, senderID int64) *store.MessagePersistData {
	sender := snapshot.Sender
	senderAddress := sender.Email
	if senderAddress == "" {
		senderAddress = sender.Phone
	}
	metadata := sql.NullString{String: string(snapshot.Metadata), Valid: true}
	return &store.MessagePersistData{
		Message: &store.Message{
			SourceID:                sourceID,
			PreserveAttachmentStats: true,
			SourceMessageID:         snapshot.SourceMessageID,
			MessageType:             snapshot.MessageType,
			SentAt:                  sql.NullTime{Time: snapshot.SentAt, Valid: true},
			SenderID:                sql.NullInt64{Int64: senderID, Valid: true},
			Subject:                 sql.NullString{String: snapshot.Title, Valid: snapshot.Title != ""},
			Snippet:                 sql.NullString{String: snapshot.Snippet, Valid: snapshot.Snippet != ""},
			SizeEstimate:            int64(len(snapshot.BodyText) + len(snapshot.BodyHTML)),
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: snapshot.SourceConversationID,
			ConversationType:     ConversationType,
			Title:                snapshot.ConversationTitle,
			Participants: []store.ConversationParticipantRef{
				{ParticipantID: senderID, Role: "member"},
			},
			PreserveExistingParticipants: true,
		},
		Metadata:   &metadata,
		References: &snapshot.Related,
		BodyText:   sql.NullString{String: snapshot.BodyText, Valid: snapshot.BodyText != ""},
		BodyHTML:   sql.NullString{String: snapshot.BodyHTML, Valid: snapshot.BodyHTML != ""},
		RawMIME:    snapshot.Raw,
		RawFormat:  RawFormat,
		Recipients: []store.RecipientSet{{
			Type:           "from",
			ParticipantIDs: []int64{senderID},
			DisplayNames:   []string{sender.Name},
			EmailAddresses: []string{sender.Email},
		}},
		PreserveLabels: true,
		FTS: &store.FTSDoc{
			Subject:  snapshot.Title,
			Body:     snapshot.BodyText,
			FromAddr: senderAddress,
		},
	}
}

// recomputeStats refreshes the conversation that holds messageID and, when
// it differs, the prior conversation.
func recomputeStats(ctx context.Context, st *store.Store, messageID, priorConversationID int64) error {
	if err := st.RecomputeConversationStatsForMessageContext(ctx, messageID); err != nil {
		return fmt.Errorf("recompute message conversation stats: %w", err)
	}
	if priorConversationID == 0 {
		return nil
	}
	current, err := st.MessageConversation(ctx, messageID)
	if err != nil {
		return fmt.Errorf("lookup message conversation: %w", err)
	}
	if current.ConversationID == priorConversationID {
		return nil
	}
	if err := st.RecomputeConversationStatsForConversationContext(ctx, priorConversationID); err != nil {
		return fmt.Errorf("recompute prior conversation stats: %w", err)
	}
	return nil
}

// storedMatches treats an unreadable stored copy as changed so the write
// repairs it.
func storedMatches(ctx context.Context, st *store.Store, prior store.MessageMetadataRecord, snapshot Snapshot) bool {
	raw, err := st.GetMessageRawContext(ctx, prior.ID)
	return err == nil && bytes.Equal(raw, snapshot.Raw) &&
		meetingarchive.JSONEvidenceEqual([]byte(prior.Metadata.String), snapshot.Metadata)
}

// resolveSender returns the sender's participant. An email or phone is a
// global identity shared with every other source; anything else becomes an
// imported identifier, see senderIdentifier.
func resolveSender(ctx context.Context, st *store.Store, sourceID int64, snapshot Snapshot) (int64, error) {
	sender := snapshot.Sender
	var (
		id  int64
		err error
	)
	switch {
	case snapshot.SenderIdentifierType != "" && sender.ID != "":
		id, err = st.EnsureParticipantByIdentifierContext(ctx, snapshot.SenderIdentifierType, sender.ID, sender.Name)
	case sender.Email != "":
		_, domain, _ := strings.Cut(sender.Email, "@")
		id, err = st.EnsureParticipantContext(ctx, sender.Email, sender.Name, domain)
		if err == nil {
			// An existing participant keeps its name; one without a name
			// takes this sender's, as the phone and identifier paths do.
			// The name came from this source's message, so its support goes
			// with the source.
			_, err = st.UpdateParticipantDisplayNameFromSourceContext(ctx, sourceID, sender.Email, sender.Name)
		}
	case sender.Phone != "":
		// Like the sender name, the number is this source's evidence.
		id, err = st.EnsurePhoneParticipantFromSourceContext(ctx, sourceID, sender.Phone, sender.Name)
	default:
		identifier := senderIdentifier(snapshot.SourceIdentifier, sender)
		if sender.ID == "" && sender.URL != "" {
			identifier, err = existingSiteIdentifier(ctx, st, sender.URL, identifier)
			if err != nil {
				return 0, fmt.Errorf("look up site sender: %w", err)
			}
		}
		id, err = st.EnsureParticipantByIdentifierContext(ctx, SenderIdentifierType, identifier, sender.Name)
	}
	if err != nil {
		return 0, fmt.Errorf("resolve message sender: %w", err)
	}
	return id, nil
}

// Prefer the canonical root if both spellings exist. Otherwise keep writing
// to a slashless sender archived before root URLs were normalized.
func existingSiteIdentifier(ctx context.Context, st *store.Store, raw, canonical string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return canonical, nil
	}
	id, _, err := st.ParticipantByIdentifierContext(ctx, SenderIdentifierType, canonical)
	if err != nil || id != 0 {
		return canonical, err
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = ""
	legacy := boundedIdentifier("url", u.String())
	id, _, err = st.ParticipantByIdentifierContext(ctx, SenderIdentifierType, legacy)
	if id != 0 {
		return legacy, nil
	}
	return canonical, err
}
