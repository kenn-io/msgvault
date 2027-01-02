package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// sourceWrite is one command's ownership of a source while it changes the
// provider and the archive. No sync or other write runs on the source meanwhile.
type sourceWrite struct {
	adapter   *storeAPIAdapter
	source    *store.Source
	execution *store.SyncExecution
}

func (a *storeAPIAdapter) ownSource(ctx context.Context, source *store.Source) (*sourceWrite, error) {
	execution, err := a.store.AcquireSyncExecutionContext(ctx, source.ID)
	if err != nil {
		code := "sync_lock_failed"
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			code = "sync_active"
		}
		return nil, draftReplyError(code, fmt.Errorf("source %d: %w", source.ID, err))
	}
	return &sourceWrite{adapter: a, source: source, execution: execution}, nil
}

// release ends ownership. Later calls do nothing.
func (w *sourceWrite) release() {
	if err := w.execution.Release(); err != nil {
		repairLogger(w.adapter.logger).Error("release source after write", "source_id", w.source.ID, "error", err)
	}
}

// refresh adds committed changes to the analytics cache, even if the caller
// disconnected. A failure is only logged, because the write already succeeded.
// Release the source first.
func (w *sourceWrite) refresh(ctx context.Context) {
	if w.adapter.draftCacheRefresh == nil {
		return
	}
	ctx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	if err := w.adapter.draftCacheRefresh(ctx, w.source.Identifier); err != nil && !errors.Is(err, context.Canceled) {
		repairLogger(w.adapter.logger).Error("analytics cache refresh failed", "source_id", w.source.ID, "error", err)
	}
}

func (w *sourceWrite) releaseAndRefresh(ctx context.Context) {
	w.release()
	w.refresh(ctx)
}

// draftRecord is the archive message for a draft that the provider accepted.
// An empty conversation keeps the draft in conversationID.
type draftRecord struct {
	sourceID        int64
	sourceMessageID string
	parsed          *msgmime.Message
	raw             []byte
	replyTo         sql.NullInt64
	conversationID  int64
	conversation    string
	labels          []store.MessageLabelRef
	attachments     *[]store.AttachmentWrite
}

func (r draftRecord) participants() []store.ParticipantPersistData {
	var participants []store.ParticipantPersistData
	for _, addresses := range [][]msgmime.Address{r.parsed.From, r.parsed.To, r.parsed.Cc, r.parsed.Bcc} {
		for _, address := range addresses {
			participants = append(participants, store.ParticipantPersistData{
				EmailAddress: address.Email, DisplayName: address.Name, Domain: address.Domain,
			})
		}
	}
	return participants
}

// build takes the participant IDs in the order participants returned them.
func (r draftRecord) build(ids []int64) *store.MessagePersistData {
	parsed := r.parsed
	if len(parsed.From) == 0 {
		return nil
	}
	senderID, body, rfc822 := ids[0], parsed.GetBodyText(), messageRFC822ID(parsed)
	recipients := func(kind string, addresses []msgmime.Address) store.RecipientSet {
		set := store.RecipientSet{Type: kind, ParticipantIDs: ids[:len(addresses)], EmailAddresses: make([]string, len(addresses))}
		for i, address := range addresses {
			set.EmailAddresses[i] = address.Email
		}
		ids = ids[len(addresses):]
		return set
	}
	from, to := recipients("from", parsed.From), recipients("to", parsed.To)
	cc, bcc := recipients("cc", parsed.Cc), recipients("bcc", parsed.Bcc)
	date := sql.NullTime{Time: parsed.Date, Valid: !parsed.Date.IsZero()}
	data := &store.MessagePersistData{
		Message: &store.Message{
			SourceID: r.sourceID, SourceMessageID: r.sourceMessageID, ConversationID: r.conversationID,
			RFC822MessageID: sql.NullString{String: rfc822, Valid: rfc822 != ""},
			MessageType:     store.MessageTypeEmail, IsFromMe: true, IdentityDerivedIsFromMe: true,
			SenderID: sql.NullInt64{Int64: senderID, Valid: true}, ReplyToMessageID: r.replyTo,
			ListID:  sql.NullString{String: parsed.ListID, Valid: parsed.ListID != ""},
			Subject: sql.NullString{String: parsed.Subject, Valid: parsed.Subject != ""},
			Snippet: sql.NullString{String: strings.TrimSpace(body), Valid: body != ""},
			SentAt:  date, InternalDate: date, SizeEstimate: int64(len(r.raw)), ArchivedAt: time.Now(),
		},
		BodyText: sql.NullString{String: body, Valid: true},
		BodyHTML: sql.NullString{String: parsed.BodyHTML, Valid: parsed.BodyHTML != ""},
		RawMIME:  r.raw, RawFormat: "mime",
		Recipients: []store.RecipientSet{from, to, cc, bcc},
		LabelRefs:  r.labels,
		FTS: &store.FTSDoc{
			Subject: parsed.Subject, Body: body, FromAddr: from.EmailAddresses[0],
			ToAddrs: strings.Join(to.EmailAddresses, " "), CcAddrs: strings.Join(cc.EmailAddresses, " "),
		},
		MIMEAttachmentReplacement: r.attachments,
	}
	if r.conversation != "" {
		data.Conversation = &store.ConversationPersistData{
			SourceConversationID: r.conversation, ConversationType: "email_thread", Title: parsed.Subject,
		}
	}
	return data
}
