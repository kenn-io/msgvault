package signalandroid

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
)

const reactionTypeEmoji = "emoji"

// Importer imports a decrypted Signal Android database into the store.
type Importer struct {
	store    *store.Store
	progress ImportProgress
}

// NewImporter creates a Signal importer.
func NewImporter(s *store.Store, progress ImportProgress) *Importer {
	if progress == nil {
		progress = NullProgress{}
	}
	return &Importer{store: s, progress: progress}
}

// run holds the state of one import.
type run struct {
	imp        *Importer
	db         *sql.DB
	schema     *schema
	opts       ImportOptions
	summary    *ImportSummary
	sourceID   int64
	syncID     int64
	recipients map[int64]sigRecipient
	groups     map[string]string
	files      map[int64]string

	selfRecipientID int64

	participants    map[int64]int64
	corroborated    map[int64]int64
	participantErrs map[int64]error
	authorTokens    map[int64][]string
	pendingReplies  map[string]bool
	deletedKeys     map[string]bool
	written         int64
}

// Import reads the Signal database at dbPath and writes its chats, messages,
// reactions and attachments under a "signal" source for opts.Phone.
// Re-running it with a newer backup updates existing messages in place and
// adds new ones.
func (imp *Importer) Import(ctx context.Context, dbPath string, opts ImportOptions) (summary *ImportSummary, retErr error) {
	startTime := time.Now()
	if opts.Limit < 0 {
		return nil, errors.New("limit must be non-negative")
	}
	phone := NormalizePhone(opts.Phone)
	if phone == "" {
		return nil, errors.New("phone number must be in E.164 format (starting with +)")
	}
	opts.Phone = phone
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultOptions().BatchSize
	}
	if opts.MaxAttachmentSize <= 0 {
		opts.MaxAttachmentSize = DefaultOptions().MaxAttachmentSize
	}

	db, err := sqliteutil.OpenReadOnlyDatabase(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("open signal database: %w", err)
	}
	defer func() { _ = db.Close() }()

	sch, err := detectSchema(ctx, db, dbPath)
	if err != nil {
		return nil, err
	}
	r := &run{
		imp: imp, db: db, schema: sch, opts: opts,
		summary:         &ImportSummary{},
		participants:    make(map[int64]int64),
		corroborated:    make(map[int64]int64),
		authorTokens:    make(map[int64][]string),
		participantErrs: make(map[int64]error),
		pendingReplies:  make(map[string]bool),
		deletedKeys:     make(map[string]bool),
	}
	if r.recipients, err = fetchRecipients(ctx, db, sch); err != nil {
		return nil, err
	}
	if r.groups, err = fetchGroupTitles(ctx, db, sch); err != nil {
		return nil, err
	}
	if err := r.resolveSelf(ctx); err != nil {
		return nil, err
	}
	if opts.AttachmentFilesDir != "" {
		if r.files, err = r.scanAttachmentFiles(opts.AttachmentFilesDir); err != nil {
			return nil, err
		}
	}

	source, err := imp.store.GetOrCreateSourceContext(ctx, SourceType, r.opts.Phone)
	if err != nil {
		return nil, fmt.Errorf("get or create source: %w", err)
	}
	r.sourceID = source.ID
	r.summary.SourceID = source.ID
	conversationIDs, err := imp.store.ListSourceConversationIDsContext(ctx, source.ID)
	if err != nil {
		return r.summary, err
	}
	archived := make(map[string]bool, len(conversationIDs))
	for _, id := range conversationIDs {
		archived[id] = true
	}
	if opts.DisplayName != "" {
		_ = imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, opts.DisplayName)
	}
	syncID, err := imp.store.StartSyncContext(ctx, source.ID, "signal_import")
	if err != nil {
		return r.summary, fmt.Errorf("start sync: %w", err)
	}
	r.syncID = syncID
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	r.imp = &scoped

	defer func() {
		// Finish reply links, counts, and the sync record after cancellation.
		finalCtx := context.WithoutCancel(ctx)
		if err := r.resolveReplies(finalCtx); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if err := r.imp.store.RecomputeConversationStatsContext(finalCtx, source.ID); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("recompute conversation stats: %w", err))
		}
		retErr = errors.Join(retErr, scoped.store.RecordImportFailuresContext(finalCtx, syncID, r.summary.failures))
		if err := r.checkpoint(finalCtx); err != nil {
			retErr = errors.Join(retErr, err)
		}
		if retErr != nil {
			_ = r.imp.store.FailSyncContext(finalCtx, syncID, retErr.Error())
		} else {
			retErr = r.imp.store.CompleteSyncContext(finalCtx, syncID, "")
		}
		if retErr == nil {
			r.summary.Duration = time.Since(startTime)
			imp.progress.OnComplete(r.summary)
		}
	}()

	imp.progress.OnStart()
	if err := r.ensureSelf(ctx); err != nil {
		return r.summary, err
	}

	threads, err := fetchThreads(ctx, db, sch)
	if err != nil {
		return r.summary, err
	}
	if err := r.resolveCorroboratedDirectRecipients(ctx, threads, archived); err != nil {
		return r.summary, err
	}
	for _, thread := range threads {
		if r.limitReached() {
			break
		}
		if err := ctx.Err(); err != nil {
			return r.summary, err
		}
		if err := r.importThread(ctx, thread, archived); err != nil {
			return r.summary, err
		}
	}

	return r.summary, ctx.Err()
}

// resolveSelf finds the account owner's recipient row from the backup
// itself: the author of outgoing messages and the recipient of incoming
// direct messages. --phone must match that row's number. A backup whose
// owner cannot be determined, or whose owner has another number, is refused
// before anything is written.
func (r *run) resolveSelf(ctx context.Context) error {
	evidence, err := ownerEvidence(ctx, r.db)
	if err != nil {
		return err
	}
	r.selfRecipientID = -1
	var best int64
	for id, count := range evidence {
		recipient, found := r.recipients[id]
		if !found || recipient.GroupID != "" {
			continue
		}
		if count > best || count == best && id < r.selfRecipientID {
			r.selfRecipientID, best = id, count
		}
	}
	if r.selfRecipientID < 0 {
		return errors.New("cannot verify --phone: the backup has no outgoing or direct incoming messages identifying its own account")
	}
	self := r.recipients[r.selfRecipientID]
	if self.E164 == "" {
		// The owner is known from message evidence but has no number to
		// check, as in a Backup V2 conversion by signalbackup-tools.
		if !r.opts.TrustPhone {
			return errors.New("cannot verify --phone: the backup does not record its own account's number; " +
				"pass --trust-phone to import it under --phone")
		}
		for id, other := range r.recipients {
			if id != r.selfRecipientID && other.E164 == r.opts.Phone {
				return errors.New("--phone matches another contact in this Signal backup, not the account that made it")
			}
		}
		r.logger().WarnContext(ctx, "signal backup does not record its own number; using --phone", "recipient_id", r.selfRecipientID)
		self.E164 = r.opts.Phone
		r.recipients[r.selfRecipientID] = self
	}
	if self.E164 != r.opts.Phone {
		return errors.New("--phone does not match the number of the account that made this Signal backup")
	}
	return nil
}

func (r *run) ensureSelf(ctx context.Context) error {
	pid, err := r.imp.store.EnsureParticipantByPhone(ctx, r.opts.Phone, r.opts.DisplayName, SourceType)
	if err != nil {
		return fmt.Errorf("ensure self participant: %w", err)
	}
	r.participants[r.selfRecipientID] = pid
	r.summary.Participants++
	return nil
}

// mergeParticipant merges existing into target and updates the run's cache.
func (r *run) mergeParticipant(ctx context.Context, existing, target int64) error {
	if existing == 0 || existing == target {
		return nil
	}
	if err := r.imp.store.MergeParticipantsContext(ctx, existing, target); err != nil {
		return fmt.Errorf("merge Signal contacts: %w", err)
	}
	for recipient, pid := range r.participants {
		if pid == existing {
			r.participants[recipient] = target
		}
	}
	return nil
}

// bindACI merges earlier ACI-only history into the phone participant and
// returns the participant that keeps the Signal ACI. When a prior person unbind
// suppresses merging existing into phoneParticipant, existing stays separate
// and keeps its ACI.
func (r *run) bindACI(ctx context.Context, phoneParticipant int64, aci string) (int64, error) {
	existing, _, err := r.imp.store.ParticipantByIdentifierContext(ctx, ACIIdentifierType, aci)
	if err != nil {
		return 0, fmt.Errorf("look up Signal identity: %w", err)
	}
	if err := r.mergeParticipant(ctx, existing, phoneParticipant); err != nil {
		if errors.Is(err, store.ErrIdentityMatchDetachmentSuppressed) {
			return existing, nil
		}
		return 0, err
	}
	if err := r.imp.store.SetParticipantIdentifierContext(ctx, phoneParticipant, ACIIdentifierType, aci); err != nil {
		return 0, err
	}
	return phoneParticipant, nil
}

// bindPNI merges earlier PNI-only history into target and records pni on it,
// unless pni already belongs to a different Signal account or phone number.
func (r *run) bindPNI(ctx context.Context, target int64, pni, aci, phone string) error {
	existing, _, err := r.imp.store.ParticipantByIdentifierContext(ctx, PNIIdentifierType, pni)
	if err != nil {
		return fmt.Errorf("look up Signal PNI: %w", err)
	}
	if existing == target {
		return nil
	}
	if existing != 0 {
		identity, err := r.imp.store.GetParticipantIdentityContext(ctx, []int64{existing, target})
		if err != nil {
			return fmt.Errorf("read Signal PNI identity: %w", err)
		}
		targetPhone := phone
		for _, member := range identity.Members {
			if member.ParticipantID == target && targetPhone == "" {
				targetPhone = member.Phone
			}
		}
		targetACIs := make(map[string]bool)
		if aci != "" {
			targetACIs[aci] = true
		}
		for _, identifier := range identity.Identifiers {
			if identifier.ParticipantID == target && identifier.Type == ACIIdentifierType {
				targetACIs[identifier.Value] = true
			}
		}
		for _, identifier := range identity.Identifiers {
			if identifier.ParticipantID == existing && identifier.Type == ACIIdentifierType {
				if len(targetACIs) == 0 || !targetACIs[identifier.Value] {
					// Leave a PNI bound to another Signal account untouched.
					return nil
				}
			}
		}
		for _, member := range identity.Members {
			if member.ParticipantID == existing && member.Phone != "" && targetPhone != "" && member.Phone != targetPhone {
				// Leave a PNI bound to another phone number untouched.
				return nil
			}
		}
		// Never merge two independently established contacts (for example, an
		// email-backed ACI contact and a separate phone-backed PNI owner on a
		// conflicted/recycled number).
		if identity.HasPhoneOrEmail(existing) && identity.HasPhoneOrEmail(target) {
			return nil
		}
		if err := r.mergeParticipant(ctx, existing, target); err != nil {
			if errors.Is(err, store.ErrIdentityMatchDetachmentSuppressed) {
				return nil
			}
			return err
		}
	}
	return r.imp.store.SetParticipantIdentifierContext(ctx, target, PNIIdentifierType, pni)
}

// participant returns the participant of a Signal recipient, creating it on
// first use. Contacts with a known number are matched by number across all
// sources; contacts Signal knows only by ACI or PNI get a Signal identifier.
// ok is false for recipients with none. err reports a store failure: the caller
// must then leave archived attribution unchanged rather than write a message
// or reaction set without this participant.
func (r *run) participant(ctx context.Context, recipientID int64) (pid int64, ok bool, err error) {
	if pid, cached := r.participants[recipientID]; cached {
		return pid, pid != 0, r.participantErrs[recipientID]
	}
	if pid, matched := r.corroborated[recipientID]; matched {
		r.participants[recipientID] = pid
		r.summary.Participants++
		return pid, true, nil
	}
	recipient, found := r.recipients[recipientID]
	switch {
	case !found || recipient.GroupID != "":
	case recipient.E164 != "":
		pid, err = r.phoneParticipant(ctx, recipient)
	case recipient.ACI != "":
		pid, err = r.aciParticipant(ctx, recipient)
	case recipient.PNI != "":
		pid, err = r.imp.store.EnsureParticipantByIdentifierContext(ctx, PNIIdentifierType, recipient.PNI, recipient.Name)
	}
	if err != nil {
		r.summary.Errors++
		err = fmt.Errorf("save Signal contact: %w", err)
		r.imp.progress.OnError(err)
		pid = 0
		r.participantErrs[recipientID] = err
	} else if pid != 0 {
		r.summary.Participants++
	}
	r.participants[recipientID] = pid
	return pid, pid != 0, err
}

func (r *run) aciParticipant(ctx context.Context, recipient sigRecipient) (int64, error) {
	pid, err := r.imp.store.EnsureParticipantByIdentifierContext(ctx, ACIIdentifierType, recipient.ACI, recipient.Name)
	if err != nil {
		return 0, err
	}
	if recipient.PNI != "" {
		return pid, r.bindPNI(ctx, pid, recipient.PNI, recipient.ACI, "")
	}
	return pid, nil
}

func (r *run) phoneParticipant(ctx context.Context, recipient sigRecipient) (int64, error) {
	existingPhonePID, err := r.imp.store.ParticipantByPhoneContext(ctx, recipient.E164)
	if err != nil {
		return 0, err
	}
	if recipient.ACI != "" && existingPhonePID != 0 {
		existingACIPID, _, err := r.imp.store.ParticipantByIdentifierContext(ctx, ACIIdentifierType, recipient.ACI)
		if err != nil {
			return 0, fmt.Errorf("look up Signal identity: %w", err)
		}
		if existingACIPID != 0 && existingACIPID != existingPhonePID {
			aciIdentity, err := r.imp.store.GetParticipantIdentityContext(ctx, []int64{existingACIPID})
			if err != nil {
				return 0, err
			}
			if aciIdentity.HasPhoneOrEmail(existingACIPID) {
				// Both contacts already exist with their own phone or email
				// (for example, a recycled number from another source). Keep
				// both separate under their existing identities.
				return r.aciParticipant(ctx, recipient)
			}
		}
	}
	pid, err := r.imp.store.EnsureParticipantByPhone(ctx, recipient.E164, "", SourceType)
	if err != nil {
		return 0, err
	}
	if recipient.ACI != "" {
		identity, err := r.imp.store.GetParticipantIdentityContext(ctx, []int64{pid})
		if err != nil {
			return 0, err
		}
		for _, identifier := range identity.Identifiers {
			if identifier.Type == ACIIdentifierType && identifier.Value != recipient.ACI {
				// A recycled number must keep the former owner's name and history.
				return r.aciParticipant(ctx, recipient)
			}
		}
	}
	phonePID := pid
	if recipient.ACI != "" {
		pid, err = r.bindACI(ctx, phonePID, recipient.ACI)
		if err != nil {
			return 0, err
		}
	}
	if recipient.Name != "" && pid == phonePID {
		pid, err = r.imp.store.EnsureParticipantByPhone(ctx, recipient.E164, recipient.Name, SourceType)
		if err != nil {
			return 0, err
		}
	}
	if recipient.PNI != "" {
		if err := r.bindPNI(ctx, pid, recipient.PNI, recipient.ACI, recipient.E164); err != nil {
			return 0, err
		}
	}
	return pid, nil
}

// tokens returns a recipient's identity tokens, preferred first, followed by
// the PNI and phone tokens a message may have been archived under before the
// recipient's ACI was known. For a group author with an ACI, it adds the
// PNIs and numbers the archive has bound to that ACI, because a limited or
// interrupted rerun can leave messages under a number the author has since
// replaced. A message ID also names the chat and the millisecond it was sent,
// so a number later recycled to someone else does not match their messages.
func (r *run) tokens(ctx context.Context, recipientID int64, direct bool) ([]string, error) {
	if recipientID == r.selfRecipientID {
		return []string{"self"}, nil
	}
	if direct {
		return []string{"peer"}, nil
	}
	if tokens, ok := r.authorTokens[recipientID]; ok {
		return tokens, nil
	}
	recipient := r.recipients[recipientID]
	tokens := recipientIDs(recipient, "", "pni:", "tel:")
	aliases, err := r.recipientAliases(ctx, recipient)
	if err != nil {
		return nil, err
	}
	for _, alias := range aliases {
		if !slices.Contains(tokens, alias) {
			tokens = append(tokens, alias)
		}
	}
	r.authorTokens[recipientID] = tokens
	return tokens, nil
}

// archivedACICandidates returns all distinct archived signal_aci values
// associated with a PNI-only or phone-only recipient across current PNI,
// current phone, and historical Signal phone identifiers.
func (r *run) archivedACICandidates(ctx context.Context, recipient sigRecipient) ([]string, error) {
	if recipient.ACI != "" {
		if norm := normalizeACI(recipient.ACI); norm != "" {
			return []string{norm}, nil
		}
		return nil, nil
	}
	var pniPID, phonePID, identPhonePID int64
	var err error
	if recipient.PNI != "" {
		pniPID, _, err = r.imp.store.ParticipantByIdentifierContext(ctx, PNIIdentifierType, recipient.PNI)
		if err != nil {
			return nil, fmt.Errorf("look up Signal PNI: %w", err)
		}
	}
	if recipient.E164 != "" {
		phonePID, err = r.imp.store.ParticipantByPhoneContext(ctx, recipient.E164)
		if err != nil {
			return nil, fmt.Errorf("look up Signal phone: %w", err)
		}
		identPhonePID, _, err = r.imp.store.ParticipantByIdentifierContext(ctx, SourceType, recipient.E164)
		if err != nil {
			return nil, fmt.Errorf("look up Signal phone identifier: %w", err)
		}
	}
	var pids []int64
	addPID := func(id int64) {
		if id != 0 && !slices.Contains(pids, id) {
			pids = append(pids, id)
		}
	}
	addPID(pniPID)
	addPID(phonePID)
	addPID(identPhonePID)
	if len(pids) == 0 {
		return nil, nil
	}
	identity, err := r.imp.store.GetParticipantIdentityContext(ctx, pids)
	if err != nil {
		return nil, fmt.Errorf("read Signal participant identity: %w", err)
	}
	var acis []string
	for _, pid := range pids {
		var found string
		ambiguous := false
		for _, identifier := range identity.Identifiers {
			if identifier.ParticipantID != pid || identifier.Type != ACIIdentifierType {
				continue
			}
			norm := normalizeACI(identifier.Value)
			if norm == "" || (found != "" && found != norm) {
				ambiguous = true
				break
			}
			found = norm
		}
		if !ambiguous && found != "" && !slices.Contains(acis, found) {
			acis = append(acis, found)
		}
	}
	return acis, nil
}

// recipientAliases follows a PNI-only or phone-only group author back to
// archived ACIs associated with their current or historical identifiers and
// their known author tokens. Group message IDs include both group ID and
// millisecond timestamp, so a recycled number only matches archived messages
// written by the original author at that exact timestamp.
func (r *run) recipientAliases(ctx context.Context, recipient sigRecipient) ([]string, error) {
	if recipient.ACI != "" {
		return r.authorTokenAliases(ctx, recipient.ACI)
	}
	acis, err := r.archivedACICandidates(ctx, recipient)
	if err != nil || len(acis) == 0 {
		return nil, err
	}
	var all []string
	for _, aci := range acis {
		if !slices.Contains(all, aci) {
			all = append(all, aci)
		}
		aliases, err := r.authorTokenAliases(ctx, aci)
		if err != nil {
			return nil, err
		}
		for _, alias := range aliases {
			if !slices.Contains(all, alias) {
				all = append(all, alias)
			}
		}
	}
	return all, nil
}

func (r *run) directChatTitle(recipientID int64) string {
	recipient := r.recipients[recipientID]
	switch {
	case recipient.Name != "":
		return recipient.Name
	case recipient.E164 != "":
		return recipient.E164
	case recipientID == r.selfRecipientID && r.opts.DisplayName != "":
		return r.opts.DisplayName
	}
	return ""
}

func (r *run) displayName(recipientID int64) string {
	if name := r.directChatTitle(recipientID); name != "" {
		return name
	}
	return "Signal user"
}

func (r *run) logger() *slog.Logger {
	return cmp.Or(r.opts.Logger, slog.Default())
}

// checkpoint records the run's counters on its sync run.
func (r *run) checkpoint(ctx context.Context) error {
	return r.imp.store.UpdateSyncCheckpointContext(ctx, r.syncID, &store.Checkpoint{
		MessagesProcessed: r.summary.MessagesProcessed,
		MessagesAdded:     r.summary.MessagesAdded,
		MessagesUpdated:   r.summary.MessagesUpdated,
		ErrorsCount:       r.summary.Errors,
	})
}

func (r *run) limitReached() bool {
	return r.opts.Limit > 0 && r.written >= int64(r.opts.Limit)
}

func (r *run) importThread(ctx context.Context, thread sigThread, archived map[string]bool) error {
	chat, chatArchived, err := r.chatArchive(ctx, thread, archived)
	if err != nil {
		return err
	}
	sourceConvID, convType, ok := conversationIdentity(chat, chatArchived)
	if !ok {
		return r.skipThread(ctx, thread)
	}
	var title string
	if convType == "group_chat" {
		title = r.groups[chat.GroupID]
	} else {
		title = r.directChatTitle(thread.RecipientID)
	}
	r.summary.ChatsProcessed++
	conversationID, err := r.imp.store.EnsureConversationWithTypeContext(ctx, r.sourceID, sourceConvID, convType, title)
	if err != nil {
		r.summary.Errors++
		r.summary.failures = append(r.summary.failures, store.ImportError{Name: sourceConvID, Err: err})
		r.imp.progress.OnError(fmt.Errorf("ensure conversation %s: %w", sourceConvID, err))
		return nil
	}
	archived[sourceConvID] = true
	progressTitle := title
	if progressTitle == "" {
		progressTitle = r.displayName(thread.RecipientID)
	}
	r.imp.progress.OnChatStart(sourceConvID, progressTitle, 0)

	members := []int64{r.selfRecipientID}
	if convType == "group_chat" {
		groupMembers, err := fetchGroupMembers(ctx, r.db, chat.GroupID)
		if err != nil {
			r.summary.Errors++
			r.summary.failures = append(r.summary.failures, store.ImportError{Name: progressTitle, Err: err})
			r.imp.progress.OnError(fmt.Errorf("members of %s: %w", progressTitle, err))
			return nil
		}
		members = append(members, groupMembers...)
	} else {
		members = append(members, thread.RecipientID)
	}
	memberCtx := ctx
	if convType == "direct_chat" {
		// Finish recording the two cached direct-chat members even if ctx was
		// just canceled so the newly ensured conversation is not left empty.
		memberCtx = context.WithoutCancel(ctx)
	}
	for _, member := range members {
		if pid, ok, _ := r.participant(memberCtx, member); ok {
			_ = r.imp.store.EnsureConversationParticipantContext(memberCtx, conversationID, pid, "member")
		}
	}

	var chatAdded int64
	conversation := store.ConversationPersistData{
		SourceConversationID: sourceConvID, ConversationType: convType, Title: title,
		PreserveExistingParticipants: true,
	}
	afterRowID := int64(0)
	for !r.limitReached() {
		if err := ctx.Err(); err != nil {
			return err
		}
		messages, err := fetchMessages(ctx, r.db, r.schema, thread.ID, afterRowID, r.opts.BatchSize)
		if err != nil {
			r.summary.Errors++
			r.summary.failures = append(r.summary.failures, store.ImportError{Name: progressTitle, Err: err})
			r.imp.progress.OnError(fmt.Errorf("messages in %s: %w", progressTitle, err))
			break
		}
		if len(messages) == 0 {
			break
		}
		afterRowID = messages[len(messages)-1].RowID
		added, err := r.importBatch(ctx, conversationID, sourceConvID, messages, conversation, members)
		if err != nil {
			return err
		}
		chatAdded += added
		if err := r.checkpoint(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		r.imp.progress.OnProgress(r.summary.MessagesProcessed, r.summary.MessagesAdded, r.summary.MessagesSkipped)
		if len(messages) < r.opts.BatchSize {
			break
		}
	}
	r.imp.progress.OnChatComplete(sourceConvID, chatAdded)
	return nil
}

// resolveCorroboratedDirectRecipients resolves phone-only or PNI-only direct
// chat recipients to their archived Signal ACI when exactly one candidate
// archived ACI chat carries corroborating message timestamps. Running this
// pass before importing threads guarantees that group membership, older group
// messages, and reactions attribute to the corroborated ACI contact regardless
// of whether the group thread appears before or after the direct chat.
func (r *run) resolveCorroboratedDirectRecipients(ctx context.Context, threads []sigThread, archived map[string]bool) error {
	for _, thread := range threads {
		if err := ctx.Err(); err != nil {
			return err
		}
		chat := r.recipients[thread.RecipientID]
		if thread.RecipientID == r.selfRecipientID || chat.GroupID != "" || chat.ACI != "" {
			continue
		}
		candidates, err := r.archivedACICandidates(ctx, chat)
		if err != nil {
			return err
		}
		var matchedACI string
		var matchCount int
		for _, aci := range candidates {
			if !archived[directACIPrefix+aci] {
				continue
			}
			matched, err := r.threadMatchesArchivedChat(ctx, thread.ID, directACIPrefix+aci)
			if err != nil {
				return err
			}
			if matched {
				matchedACI = aci
				matchCount++
			}
		}
		if matchCount != 1 {
			continue
		}
		aciPID, _, err := r.imp.store.ParticipantByIdentifierContext(ctx, ACIIdentifierType, matchedACI)
		if err != nil {
			return fmt.Errorf("look up Signal ACI participant: %w", err)
		}
		if aciPID != 0 {
			r.corroborated[thread.RecipientID] = aciPID
		}
		chat.ACI = matchedACI
		r.recipients[thread.RecipientID] = chat
	}
	return nil
}

// chatArchive returns the thread's chat and the archived chats it may reuse.
// An archived PNI or phone chat counts only if this contact's participant
// already shares it with the owner, so a recycled number or conflicting PNI
// never inherits another contact's conversation. The verified owner's own
// thread (Note to Self) keeps its archived phone chat.
func (r *run) chatArchive(ctx context.Context, thread sigThread, archived map[string]bool) (sigRecipient, map[string]bool, error) {
	chat := r.recipients[thread.RecipientID]
	if thread.RecipientID == r.selfRecipientID || chat.GroupID != "" {
		return chat, archived, nil
	}
	pid, ok, err := r.participant(ctx, thread.RecipientID)
	if err != nil || !ok || (chat.ACI != "" && archived[directACIPrefix+chat.ACI]) {
		return chat, archived, err
	}
	keys, err := r.sharedChats(ctx, pid, archived)
	if err != nil {
		return chat, nil, err
	}
	owned := make(map[string]bool, len(archived))
	for key := range archived {
		owned[key] = !renumberable(key, archived) || slices.Contains(keys, key)
	}
	if (chat.ACI != "" || chat.E164 != "") && chat.PNI != "" && archived[directPNIPrefix+chat.PNI] && !owned[directPNIPrefix+chat.PNI] {
		chat.PNI = ""
	}
	if chat.ACI != "" && chat.E164 != "" && archived[directPhonePrefix+chat.E164] && !owned[directPhonePrefix+chat.E164] {
		chat.E164 = ""
	}
	if chat.ACI != "" && !owned[directACIPrefix+chat.ACI] && !owned[directPNIPrefix+chat.PNI] && len(keys) > 0 {
		if pni, isPNI := strings.CutPrefix(keys[0], directPNIPrefix); isPNI {
			chat.PNI = pni
		} else {
			chat.E164 = strings.TrimPrefix(keys[0], directPhonePrefix)
		}
	}
	return chat, owned, nil
}

// threadMatchesArchivedChat reports whether any message in threadID matches an
// already-archived message in sourceConvID by direction and sent timestamp.
func (r *run) threadMatchesArchivedChat(ctx context.Context, threadID int64, sourceConvID string) (bool, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT COALESCE(o.date_sent, m.date_sent), m.type
		FROM message m
		LEFT JOIN message o ON o._id = m.original_message_id
		WHERE m.thread_id = ? AND m.latest_revision_id IS NULL
		  AND COALESCE(o.date_sent, m.date_sent) > 0`, threadID)
	if err != nil {
		return false, fmt.Errorf("read Signal thread timestamps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []string
	seen := make(map[string]bool)
	for rows.Next() {
		var dateSent, msgType int64
		if err := rows.Scan(&dateSent, &msgType); err != nil {
			return false, fmt.Errorf("scan Signal thread timestamp: %w", err)
		}
		token := "peer"
		if isOutgoing(msgType) {
			token = "self"
		}
		key := fmt.Sprintf("%s:%s:%d", sourceConvID, token, dateSent)
		if !seen[key] {
			seen[key] = true
			candidates = append(candidates, key)
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate Signal thread timestamps: %w", err)
	}
	if len(candidates) == 0 {
		return false, nil
	}
	found, err := r.imp.store.MessageExistsBatchContext(ctx, r.sourceID, candidates)
	if err != nil {
		return false, fmt.Errorf("match Signal archived chat messages: %w", err)
	}
	return len(found) > 0, nil
}

// renumberable reports whether key is an archived PNI or phone chat.
func renumberable(key string, archived map[string]bool) bool {
	return archived[key] && (strings.HasPrefix(key, directPNIPrefix) || strings.HasPrefix(key, directPhonePrefix))
}

// sharedChats returns the archived PNI or phone chats of this source that the
// owner shares with participant pid.
func (r *run) sharedChats(ctx context.Context, pid int64, archived map[string]bool) ([]string, error) {
	if pid == 0 {
		return nil, nil
	}
	shared, err := r.imp.store.SharedConversationsContext(ctx, r.participants[r.selfRecipientID], pid)
	var keys []string
	for _, conversation := range shared {
		if conversation.SourceID == r.sourceID && renumberable(conversation.SourceConversationID, archived) {
			keys = append(keys, conversation.SourceConversationID)
		}
	}
	return keys, err
}

func (r *run) skipThread(ctx context.Context, thread sigThread) error {
	var count int64
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE thread_id = ? AND latest_revision_id IS NULL`, thread.ID).Scan(&count); err != nil {
		return fmt.Errorf("count skipped chat messages: %w", err)
	}
	r.summary.ChatsSkipped++
	r.summary.MessagesProcessed += count
	r.summary.MessagesSkipped += count
	return nil
}

// pendingMessage is a message row that passed the filters, with its ID.
type pendingMessage struct {
	row       sigMessage
	chatID    string
	id        string
	aliases   []string // older IDs the archive may hold the message under
	rekeyFrom string   // archived ID the write replaces with id in its transaction
	rootID    int64
	senderID  int64
}

func (r *run) importBatch(ctx context.Context, conversationID int64, sourceConvID string, messages []sigMessage, conversation store.ConversationPersistData, members []int64) (int64, error) {
	var pending []pendingMessage
	var ids []string
	var lookupRows, roots []int64
	for _, m := range messages {
		r.summary.MessagesProcessed++
		if skipReason(m) != "" {
			r.summary.MessagesSkipped++
			continue
		}
		author := m.AuthorID
		if isOutgoing(m.Type) {
			author = r.selfRecipientID
		}
		tokens, err := r.tokens(ctx, author, conversation.ConversationType == "direct_chat")
		if err != nil {
			return 0, err
		}
		if len(tokens) == 0 || m.DateSent <= 0 {
			r.summary.MessagesSkipped++
			continue
		}
		rootID := m.RowID
		if m.OriginalRowID.Valid {
			rootID = m.OriginalRowID.Int64
		}
		candidates := messageIDs(sourceConvID, tokens, m.DateSent)
		pending = append(pending, pendingMessage{row: m, chatID: sourceConvID, id: candidates[0], aliases: candidates[1:], rootID: rootID, senderID: author})
		ids = append(ids, candidates...)
		if m.RemoteDeleted == 0 {
			lookupRows = append(lookupRows, m.RowID)
			roots = append(roots, rootID)
		}
	}
	if len(pending) == 0 {
		return 0, nil
	}

	stored, err := r.imp.store.StoredMessagesContext(ctx, r.sourceID, rawFormat, ids)
	if err != nil {
		return 0, fmt.Errorf("look up archived Signal messages: %w", err)
	}
	existing := make(map[string]int64, len(stored))
	storedByID := make(map[int64]store.StoredMessage, len(stored))
	for k, v := range stored {
		existing[k] = v.ID
		storedByID[v.ID] = v
	}
	attachments, err := fetchAttachments(ctx, r.db, r.schema, lookupRows)
	if err != nil {
		return 0, fmt.Errorf("read Signal attachments: %w", err)
	}
	reactions, err := fetchReactions(ctx, r.db, roots)
	reactionsRead := err == nil
	if err != nil {
		// Keep the archived reactions rather than replacing them with an
		// empty snapshot the backup did not actually contain.
		r.summary.Errors++
		r.imp.progress.OnError(err)
	}
	mentions, err := fetchMentions(ctx, r.db, lookupRows)
	if err != nil {
		return 0, fmt.Errorf("read Signal mentions: %w", err)
	}
	polls, err := fetchPolls(ctx, r.db, r.schema, lookupRows)
	if err != nil {
		return 0, fmt.Errorf("read Signal polls: %w", err)
	}

	var added int64
	markDeleted := func(p pendingMessage) {
		r.deletedKeys[p.id] = true
		for _, alias := range p.aliases {
			r.deletedKeys[alias] = true
		}
	}
	isDeletedInRun := func(p pendingMessage) bool {
		if r.deletedKeys[p.id] {
			return true
		}
		for _, alias := range p.aliases {
			if r.deletedKeys[alias] {
				return true
			}
		}
		return false
	}
	for _, p := range pending {
		if r.limitReached() {
			break
		}
		p.row.Poll = polls[p.row.RowID]
		rowAttachments := attachments[p.row.RowID]
		archivedID, isExisting := r.resolveArchivedID(ctx, existing, &p)
		if p.row.RemoteDeleted != 0 && !isExisting {
			markDeleted(p)
			r.summary.MessagesSkipped++
			continue
		}
		if p.row.RemoteDeleted == 0 && !isExisting && isDeletedInRun(p) {
			r.summary.MessagesSkipped++
			continue
		}
		var rowReactions []sigReaction
		if reactionsRead {
			rowReactions = reactions[p.rootID]
		}
		archivedMsg := storedByID[archivedID]
		messageID, skipped, err := r.writeMessage(ctx, conversationID, archivedID, archivedMsg, conversation, members, p, rowAttachments,
			reactionsRead, rowReactions, mentions[p.row.RowID])
		if skipped {
			r.summary.MessagesSkipped++
			continue
		}
		if messageID != 0 {
			added += r.recordWrite(existing, p, messageID, isExisting)
			deletedAt := archivedMsg.DeletedFromSourceAt
			if p.row.RemoteDeleted != 0 && !deletedAt.Valid {
				deletedAt = sql.NullTime{Time: time.Now(), Valid: true}
			}
			storedByID[messageID] = store.StoredMessage{
				ID:                  messageID,
				SenderID:            archivedMsg.SenderID,
				DeletedFromSourceAt: deletedAt,
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return added, ctx.Err()
			}
			r.summary.Errors++
			r.imp.progress.OnError(fmt.Errorf("write Signal message %s: %w", p.id, err))
			continue
		}
	}
	return added, nil
}

// resolveArchivedID keeps the archived key on unsend. Only a live write
// can upgrade a phone or PNI key, in the same transaction as the restore.
func (r *run) resolveArchivedID(ctx context.Context, existing map[string]int64, p *pendingMessage) (int64, bool) {
	preferredID := p.id
	archivedID, isExisting := keepArchivedID(existing, p)
	if !isExisting {
		return 0, false
	}
	if p.row.RemoteDeleted != 0 {
		// A former group member may appear only on the unsend. Bind their
		// identifiers for later ACI-only or PNI-only reruns while keeping the
		// archived key. A failure is already counted; the unsend still applies.
		_, _, _ = r.participant(ctx, p.senderID)
		return archivedID, true
	}
	if p.id == preferredID {
		return archivedID, true
	}
	_, token, _, ok := parseGroupMessageID(p.id)
	if ok && (strings.HasPrefix(token, "tel:") || (strings.HasPrefix(token, "pni:") && r.recipients[p.senderID].ACI != "")) {
		p.rekeyFrom, p.id = p.id, preferredID
	}
	return archivedID, true
}

// recordWrite counts a committed write and returns 1 for a new message. A
// committed rekey moves the message to its preferred ID in existing.
func (r *run) recordWrite(existing map[string]int64, p pendingMessage, messageID int64, isExisting bool) int64 {
	if isExisting {
		r.summary.MessagesUpdated++
		if p.rekeyFrom != "" {
			delete(existing, p.rekeyFrom)
			existing[p.id] = messageID
		}
		return 0
	}
	// Pre-191 backups can repeat a message; a later copy is an update.
	existing[p.id] = messageID
	r.written++
	r.summary.MessagesAdded++
	return 1
}

// persistMessage rolls back any key change if the live message or its
// deletion mark cannot be updated.
func (r *run) persistMessage(ctx context.Context, archivedID int64, p pendingMessage, data *store.MessagePersistData) (int64, error) {
	st := r.imp.store
	if archivedID == 0 {
		return st.PersistMessageContext(ctx, data)
	}
	var messageID int64
	err := st.WithSourceWriteTxContext(ctx, r.sourceID, func(ctx context.Context) error {
		if err := r.rekeyArchived(ctx, archivedID, p); err != nil {
			return err
		}
		var err error
		if messageID, err = st.PersistMessageContext(ctx, data); err != nil {
			return err
		}
		return nil
	})
	return messageID, err
}

// rekeyArchived runs inside the live message's transaction.
func (r *run) rekeyArchived(ctx context.Context, archivedID int64, p pendingMessage) error {
	if p.rekeyFrom == "" {
		return nil
	}
	rekeyed, err := r.imp.store.RekeyMessageSourceID(ctx, archivedID, p.rekeyFrom, p.id)
	if err != nil {
		return err
	}
	if !rekeyed {
		return fmt.Errorf("message %s changed; run the import again", p.rekeyFrom)
	}
	return nil
}

// keepArchivedID resolves p to the ID the archive already holds it under,
// keeping a PNI or phone ID the way conversationIdentity keeps a chat ID.
func keepArchivedID(existing map[string]int64, p *pendingMessage) (int64, bool) {
	for _, id := range append([]string{p.id}, p.aliases...) {
		if archivedID, ok := existing[id]; ok {
			p.id = id
			return archivedID, true
		}
	}
	return 0, false
}

func trimCaptions(body string, attachments []sigAttachment) string {
	for _, a := range slices.Backward(attachments) {
		if a.Caption != "" {
			body = strings.TrimSuffix(body, "\n\n"+a.Caption)
		}
	}
	return body
}

func appendCaptions(body string, attachments []sigAttachment) string {
	for _, a := range attachments {
		if a.Caption != "" && a.Caption != body {
			if body != "" {
				body += "\n\n"
			}
			body += a.Caption
		}
	}
	return body
}

func isOlderRevision(incoming, archived sigMessage) bool {
	if archived.RevisionDateSent > 0 && incoming.RevisionDateSent < archived.RevisionDateSent {
		return true
	}
	if archived.RevisionDateSent > 0 && incoming.RevisionDateSent == archived.RevisionDateSent &&
		archived.OriginalRowID.Valid && !incoming.OriginalRowID.Valid {
		return true
	}
	return false
}

func (r *run) writeMessage(
	ctx context.Context, conversationID, archivedID int64, archivedMsg store.StoredMessage, conversation store.ConversationPersistData, members []int64, p pendingMessage,
	attachments []sigAttachment, reactionsRead bool, reactions []sigReaction, mentions []sigMention,
) (int64, bool, error) {
	archivedDeleted := archivedMsg.DeletedFromSourceAt.Valid
	m := p.row
	st := r.imp.store
	if m.RemoteDeleted != 0 {
		// Keep the archived text, as the unsend row has none. The body can be
		// the only copy of a long message: the raw record holds just a preview.
		if err := st.MarkMessageDeletedContext(ctx, r.sourceID, p.id); err != nil {
			return 0, false, fmt.Errorf("mark Signal message deleted: %w", err)
		}
		return archivedID, false, nil
	}
	if archivedID != 0 && archivedDeleted {
		// A message deleted for everyone in Signal is permanent; replaying an
		// older backup that still holds a live copy must not un-delete or
		// overwrite it.
		return 0, true, nil
	}
	var previous sigMessage
	var archivedBody string
	var previousValid bool
	if archivedID != 0 {
		var archivedRaw []byte
		var err error
		archivedBody, archivedRaw, err = st.GetMessageBodyAndRawContext(ctx, archivedID)
		if err != nil {
			return 0, false, fmt.Errorf("read archived Signal revision: %w", err)
		}
		previousValid = json.Unmarshal(archivedRaw, &previous) == nil
		if previousValid && isOlderRevision(m, previous) {
			// Keep the newer archived revision (and its preview/attachment
			// state) when replaying an older backup.
			return 0, true, nil
		}
	}
	var found, missing int64
	body, preservedBody := "", false
	if m.Body.Valid {
		body = applyMentions(m.Body.String, mentions, r.displayName)
	}
	archivedText := trimCaptions(archivedBody, attachments)
	sameRevision := previousValid && previous.RevisionDateSent == m.RevisionDateSent && previous.Body == m.Body
	for _, a := range attachments {
		if a.ContentType == "text/x-signal-plain" {
			found++
			if name, ok := r.files[a.ID]; ok {
				file, err := export.OpenAttachmentSource(filepath.Join(r.opts.AttachmentFilesDir, name), r.opts.MaxAttachmentSize)
				var full []byte
				if err == nil {
					full, err = io.ReadAll(io.LimitReader(file, r.opts.MaxAttachmentSize+1))
					err = errors.Join(err, file.Close())
					if int64(len(full)) > r.opts.MaxAttachmentSize {
						err = fmt.Errorf("long text exceeds maximum attachment size of %d bytes", r.opts.MaxAttachmentSize)
					}
				}
				if err == nil && len(full) > 0 && !strings.HasPrefix(m.Body.String, string(full)) {
					text := applyMentions(string(full), mentions, r.displayName)
					if !sameRevision || strings.HasPrefix(text, archivedText) {
						body = text
						continue
					}
				}
				if err != nil {
					r.summary.Errors++
					r.summary.failures = append(r.summary.failures, store.ImportError{Name: cmp.Or(a.FileName, name), Err: err})
					r.imp.progress.OnError(fmt.Errorf("read long text: %w", err))
				}
			}
			missing++
			if sameRevision && !strings.HasPrefix(body, archivedText) {
				body, preservedBody = archivedBody, true
			}
		}
	}
	if !preservedBody {
		body = appendCaptions(body, attachments)
		if m.Poll == nil && !r.schema.hasPolls && sameRevision && previous.Poll != nil {
			m.Poll = previous.Poll
		}
		body = formatPollText(body, m.Poll)
	}
	if cards := contactCardText(m.SharedContacts); !preservedBody && cards != "" {
		if body != "" {
			body += "\n\n"
		}
		body += cards
	}

	var senderID sql.NullInt64
	// Preserve the archived sender when replaying an older ACI-less backup over
	// an existing group message so group attribution never depends on import
	// order or gets reassigned to a new holder of a recycled phone number.
	if archivedID != 0 && archivedMsg.SenderID.Valid && conversation.ConversationType == "group_chat" &&
		p.senderID != r.selfRecipientID && r.recipients[p.senderID].ACI == "" {
		senderID = archivedMsg.SenderID
	} else {
		pid, ok, err := r.participant(ctx, p.senderID)
		if err != nil {
			// Writing now would clear the archived sender; leave the message as is.
			return 0, false, err
		}
		if ok {
			senderID = sql.NullInt64{Int64: pid, Valid: true}
		}
	}
	msg := store.Message{
		ConversationID:  conversationID,
		SourceID:        r.sourceID,
		SourceMessageID: p.id,
		MessageType:     MessageType,
		SentAt:          millisTime(m.DateSent),
		ReceivedAt:      millisTime(m.DateReceived),
		SenderID:        senderID,
		IsFromMe:        isOutgoing(m.Type),
		Snippet:         sql.NullString{String: textcut.PrefixRunes(body, snippetRunes), Valid: body != ""},
		// Signal marks a message sent only once the server accepted it;
		// outbox, sending and failed messages did not leave the phone.
		IsSent:                  sql.NullBool{Bool: isSent(m.Type), Valid: true},
		SizeEstimate:            int64(len(body)),
		PreserveAttachmentStats: true,
		ArchivedAt:              time.Now(),
	}
	raw, err := json.Marshal(m, json.Deterministic(true))
	if err != nil {
		return 0, false, err
	}
	prepared, mediaFound, mediaMissing := r.prepareAttachments(ctx, attachments)
	writes, err := r.attachmentChanges(ctx, archivedID, prepared, mediaMissing > 0)
	if err != nil {
		return 0, false, err
	}
	if senderID.Valid {
		conversation.Participants = []store.ConversationParticipantRef{{ParticipantID: senderID.Int64, Role: "member"}}
	}
	data := store.MessagePersistData{
		Conversation: &conversation,
		Message:      &msg, BodyText: sql.NullString{String: body, Valid: body != ""},
		RawMIME: raw, RawFormat: rawFormat, Edited: m.OriginalRowID.Valid,
		Attachments: writes, PreserveLabels: true, IndexStoredFTS: true,
	}
	if senderID.Valid {
		data.Recipients = append(data.Recipients, store.RecipientSet{
			Type: "from", ParticipantIDs: []int64{senderID.Int64}, DisplayNames: []string{r.displayName(p.senderID)},
		})
	}
	to, err := r.toRecipients(ctx, members, senderID)
	if err != nil {
		// Group recipients are written only once, so archiving now would lose them.
		return 0, false, err
	}
	if len(to.ParticipantIDs) > 0 && (archivedID == 0 || conversation.ConversationType == "direct_chat") {
		data.Recipients = append(data.Recipients, to)
	}
	parentID, err := r.quotedMessageID(ctx, p.chatID, conversation.ConversationType == "direct_chat", m)
	if err != nil {
		return 0, false, err
	}
	if parentID != "" {
		metadata, err := json.Marshal(map[string]string{"referenced_message_id": parentID})
		if err != nil {
			return 0, false, err
		}
		data.Metadata = &sql.NullString{String: string(metadata), Valid: true}
		existing, err := st.MessageExistsBatchContext(ctx, r.sourceID, []string{parentID})
		if err != nil {
			return 0, false, err
		}
		if id, ok := existing[parentID]; ok {
			msg.ReplyToMessageID = sql.NullInt64{Int64: id, Valid: true}
		}
	}

	if reactionsRead {
		// The backup holds each message's current reactions; replace the
		// archived set so removed and changed reactions disappear.
		refs := make([]store.ReactionRef, 0, len(reactions))
		for _, reaction := range reactions {
			pid, ok, err := r.participant(ctx, reaction.AuthorID)
			if err != nil {
				return 0, false, err
			}
			if !ok || reaction.Emoji == "" {
				continue
			}
			refs = append(refs, store.ReactionRef{
				ParticipantID: pid, Type: reactionTypeEmoji, Value: reaction.Emoji,
				CreatedAt: millisTime(reaction.DateSent).Time,
			})
		}
		data.Reactions = &refs
	}
	messageID, err := r.persistMessage(ctx, archivedID, p, &data)
	if err != nil {
		return 0, false, err
	}
	if archivedID != 0 && mediaMissing == 0 {
		if err := r.reconcileAttachments(ctx, messageID, prepared); err != nil {
			return messageID, false, err
		}
	}
	r.summary.AttachmentsFound += found + mediaFound
	r.summary.AttachmentsMissing += missing + mediaMissing
	if data.Edited && (archivedID == 0 || previous.RevisionDateSent != m.RevisionDateSent) {
		r.summary.MessagesEdited++
	}
	if data.Reactions != nil {
		r.summary.ReactionsAdded += data.ReactionsAdded
	}
	if msg.ReplyToMessageID.Valid {
		r.summary.RepliesLinked++
	} else if parentID != "" {
		r.pendingReplies[p.id] = true
	} else if m.QuoteID > 0 && m.QuoteAuthor > 0 && parentID == "" {
		r.summary.RepliesUnresolved++
	}
	return messageID, false, nil
}

// toRecipients lists the members other than the sender, skipping members
// without a participant and failing when a participant cannot be written.
func (r *run) toRecipients(ctx context.Context, members []int64, senderID sql.NullInt64) (store.RecipientSet, error) {
	to := store.RecipientSet{Type: "to"}
	seen := make(map[int64]bool)
	if senderID.Valid {
		seen[senderID.Int64] = true
	}
	for _, member := range members {
		pid, ok, err := r.participant(ctx, member)
		if err != nil {
			return to, err
		}
		if ok && !seen[pid] {
			seen[pid] = true
			to.ParticipantIDs = append(to.ParticipantIDs, pid)
			to.DisplayNames = append(to.DisplayNames, r.displayName(member))
		}
	}
	return to, nil
}

// quotedMessageID resolves quotes to an edit's original identity before writing.
func (r *run) quotedMessageID(ctx context.Context, chatID string, direct bool, m sigMessage) (string, error) {
	if m.QuoteID <= 0 || m.QuoteAuthor <= 0 {
		return "", nil
	}
	tokens, err := r.tokens(ctx, m.QuoteAuthor, direct)
	if err != nil || len(tokens) == 0 {
		return "", err
	}
	timestamp := m.QuoteID
	var original int64
	err = r.db.QueryRowContext(ctx, `SELECT COALESCE(o.date_sent, m.date_sent)
      FROM message m LEFT JOIN message o ON o._id = m.original_message_id
      WHERE m.thread_id = ? AND m.from_recipient_id = ? AND m.date_sent = ? LIMIT 1`, m.ThreadID, m.QuoteAuthor, m.QuoteID).Scan(&original)
	if err == nil {
		timestamp = original
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("resolve quoted revision: %w", err)
	}
	candidates := messageIDs(chatID, tokens, timestamp)
	existing, err := r.imp.store.MessageExistsBatchContext(ctx, r.sourceID, candidates)
	if err != nil {
		return "", fmt.Errorf("look up archived Signal quote: %w", err)
	}
	p := pendingMessage{id: candidates[0], aliases: candidates[1:]}
	keepArchivedID(existing, &p)
	return p.id, nil
}

func (r *run) resolveReplies(ctx context.Context) error {
	before, err := r.imp.store.ListUnresolvedMessageReplies(r.sourceID, MessageType)
	if err != nil {
		return err
	}
	if err := r.imp.store.ResolveDeferredMessageRepliesContext(ctx, r.sourceID, MessageType, r.opts.BatchSize); err != nil {
		return fmt.Errorf("resolve Signal replies: %w", err)
	}
	after, err := r.imp.store.ListUnresolvedMessageReplies(r.sourceID, MessageType)
	if err != nil {
		return err
	}
	if len(after) > 0 {
		if err := r.resolveAliasedReplies(ctx, after); err != nil {
			return err
		}
		after, err = r.imp.store.ListUnresolvedMessageReplies(r.sourceID, MessageType)
		if err != nil {
			return err
		}
	}
	r.summary.RepliesLinked += int64(len(before) - len(after))
	for _, reply := range after {
		if r.pendingReplies[reply.SourceMessageID] {
			r.summary.RepliesUnresolved++
		}
	}
	return nil
}

// resolveAliasedReplies links still-unresolved group replies whose stored
// referenced_message_id used an older author token (such as tel: or pni:) while
// the parent arrived under another known identity (such as the author's ACI).
func (r *run) resolveAliasedReplies(ctx context.Context, unresolved []store.UnresolvedMessageReply) error {
	type candidateReply struct {
		sourceMessageID string
		parents         []string
	}
	aliasCache := make(map[string][]string)
	var pending []candidateReply
	var lookupIDs []string
	seenLookup := make(map[string]bool)
	for _, reply := range unresolved {
		var metadata struct {
			ReferencedMessageID string `json:"referenced_message_id"`
		}
		if err := json.Unmarshal([]byte(reply.Metadata), &metadata); err != nil {
			return fmt.Errorf("decode reply metadata for %s: %w", reply.SourceMessageID, err)
		}
		chatID, authorToken, dateSent, ok := parseGroupMessageID(metadata.ReferencedMessageID)
		if !ok || authorToken == "self" {
			continue
		}
		aliases, cached := aliasCache[authorToken]
		if !cached {
			var err error
			aliases, err = r.authorTokenAliases(ctx, authorToken)
			if err != nil {
				return err
			}
			aliasCache[authorToken] = aliases
		}
		if len(aliases) == 0 {
			continue
		}
		parents := make([]string, 0, len(aliases))
		for _, alt := range aliases {
			candidate := chatID + ":" + alt + ":" + dateSent
			parents = append(parents, candidate)
			if !seenLookup[candidate] {
				seenLookup[candidate] = true
				lookupIDs = append(lookupIDs, candidate)
			}
		}
		pending = append(pending, candidateReply{sourceMessageID: reply.SourceMessageID, parents: parents})
	}
	if len(lookupIDs) == 0 {
		return nil
	}
	existing, err := r.imp.store.MessageExistsBatchContext(ctx, r.sourceID, lookupIDs)
	if err != nil {
		return fmt.Errorf("look up aliased Signal reply parents: %w", err)
	}
	for _, item := range pending {
		for _, parent := range item.parents {
			if _, ok := existing[parent]; ok {
				if err := r.imp.store.SetReplyToContext(ctx, r.sourceID, item.sourceMessageID, parent); err != nil {
					return fmt.Errorf("resolve aliased reply %s: %w", item.sourceMessageID, err)
				}
				break
			}
		}
	}
	return nil
}

// authorTokenAliases returns other group author tokens (ACI, pni:<UUID>,
// tel:<E.164>) known to belong to the same Signal contact as token.
func (r *run) authorTokenAliases(ctx context.Context, token string) ([]string, error) {
	var pid int64
	var err error
	var phone, pni, aci string
	switch {
	case strings.HasPrefix(token, "tel:"):
		phone = strings.TrimPrefix(token, "tel:")
		pid, _, err = r.imp.store.ParticipantByIdentifierContext(ctx, SourceType, phone)
	case strings.HasPrefix(token, "pni:"):
		pni = strings.TrimPrefix(token, "pni:")
		pid, _, err = r.imp.store.ParticipantByIdentifierContext(ctx, PNIIdentifierType, pni)
	default:
		aci = normalizeACI(token)
		if aci == "" {
			return nil, nil
		}
		pid, _, err = r.imp.store.ParticipantByIdentifierContext(ctx, ACIIdentifierType, aci)
	}
	if err != nil {
		return nil, fmt.Errorf("look up Signal reply author: %w", err)
	}
	var acis, pnis, phones []string
	addUnique := func(dst *[]string, value string) {
		if value != "" && value != token && !slices.Contains(*dst, value) {
			*dst = append(*dst, value)
		}
	}
	storeHasACI := false
	if pid != 0 {
		identity, err := r.imp.store.GetParticipantIdentityContext(ctx, []int64{pid})
		if err != nil {
			return nil, fmt.Errorf("read Signal reply author identity: %w", err)
		}
		for _, identifier := range identity.Identifiers {
			switch identifier.Type {
			case ACIIdentifierType:
				storeHasACI = true
				addUnique(&acis, identifier.Value)
			case PNIIdentifierType:
				addUnique(&pnis, "pni:"+identifier.Value)
			case SourceType:
				addUnique(&phones, "tel:"+identifier.Value)
			}
		}
		for _, member := range identity.Members {
			if member.Phone != "" {
				addUnique(&phones, "tel:"+member.Phone)
			}
		}
	}
	for _, rec := range r.recipients {
		if rec.GroupID != "" {
			continue
		}
		matched := (phone != "" && rec.E164 == phone) || (pni != "" && rec.PNI == pni) || (aci != "" && rec.ACI == aci)
		if !matched {
			continue
		}
		if aci != "" || !storeHasACI {
			addUnique(&acis, rec.ACI)
			if rec.PNI != "" {
				addUnique(&pnis, "pni:"+rec.PNI)
			}
			if rec.E164 != "" {
				addUnique(&phones, "tel:"+rec.E164)
			}
		}
	}
	return slices.Concat(acis, pnis, phones), nil
}

// attachmentChanges selects new source parts and changed metadata for persistence.
// When incomplete is true, metadata updates to already-archived parts are
// deferred until all files on the message are available.
func (r *run) attachmentChanges(ctx context.Context, archivedID int64, prepared []store.AttachmentWrite, incomplete bool) ([]store.AttachmentWrite, error) {
	archived := make(map[string]store.AttachmentRef)
	if archivedID != 0 {
		refs, err := r.imp.store.MessageMIMEAttachmentsContext(ctx, archivedID)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			archived[ref.SourcePartKey] = ref
		}
	}
	var writes []store.AttachmentWrite
	for _, a := range prepared {
		ref, ok := archived[a.SourcePartKey]
		if ok && (incomplete || (ref.Filename == a.Filename && ref.MimeType == a.MIMEType &&
			ref.Width == a.Width && ref.Height == a.Height && ref.MediaType == a.MediaType &&
			ref.Role == a.Role && ref.RoleSource == a.RoleSource)) {
			continue
		}
		writes = append(writes, a)
	}
	return writes, nil
}

func (r *run) reconcileAttachments(ctx context.Context, messageID int64, prepared []store.AttachmentWrite) error {
	keep := make([]string, 0, len(prepared))
	for _, a := range prepared {
		keep = append(keep, a.SourcePartKey)
	}
	if err := r.imp.store.DeleteMIMEAttachmentsExceptContext(ctx, messageID, keep); err != nil {
		return fmt.Errorf("remove obsolete Signal attachments: %w", err)
	}
	return r.imp.store.RecomputeMessageAttachmentStatsContext(ctx, messageID)
}

// prepareAttachments returns every source part whose file was successfully stored.
func (r *run) prepareAttachments(ctx context.Context, attachments []sigAttachment) ([]store.AttachmentWrite, int64, int64) {
	var prepared []store.AttachmentWrite
	var found, missing int64
	occurrences := make(map[string]int)
	for _, a := range attachments {
		if a.ContentType == "text/x-signal-plain" {
			continue
		}
		found++
		name, ok := r.files[a.ID]
		if !ok || r.opts.AttachmentsDir == "" {
			missing++
			continue
		}
		storagePath, contentHash, size, err := r.storeAttachment(ctx, filepath.Join(r.opts.AttachmentFilesDir, name))
		if err != nil {
			r.summary.Errors++
			r.summary.failures = append(r.summary.failures, store.ImportError{Name: cmp.Or(a.FileName, name), Err: err})
			r.imp.progress.OnError(fmt.Errorf("store %s: %w", name, err))
		}
		if err != nil || storagePath == "" {
			missing++
			continue
		}
		key := fmt.Sprintf("signal:attachment:%s:%d", contentHash, occurrences[contentHash])
		occurrences[contentHash]++
		mediaType := attachmentMediaType(a)
		role, roleSource := a.Role, store.AttachmentRoleSourceImporterSemantics
		if role != store.AttachmentRoleStandalone {
			roleSource = store.AttachmentRoleSourceProviderExplicit
		}
		if mediaType == "sticker" {
			role, roleSource = store.AttachmentRoleSticker, store.AttachmentRoleSourceProviderExplicit
		}
		prepared = append(prepared, store.AttachmentWrite{Filename: a.FileName, MIMEType: a.ContentType, StoragePath: storagePath,
			ContentHash: contentHash, Size: size, MediaType: mediaType, Width: a.Width, Height: a.Height,
			Role: role, RoleSource: roleSource, SourcePartKey: key})
	}
	return prepared, found, missing
}

func (r *run) storeAttachment(ctx context.Context, source string) (string, string, int64, error) {
	hash, size, err := export.HashAttachmentSource(ctx, source, r.opts.MaxAttachmentSize)
	if err != nil {
		return "", "", 0, err
	}
	blobs, err := attachmentstore.New(packcatalog.New(r.imp.store), r.opts.AttachmentsDir)
	if err != nil {
		return "", hash, size, err
	}
	defer func() { _ = blobs.Close() }()
	reader, _, err := blobs.OpenStream(ctx, hash)
	if err == nil {
		_, readErr := io.Copy(io.Discard, reader)
		if err := errors.Join(readErr, reader.Close()); err != nil {
			return "", hash, size, err
		}
		return hash[:2] + "/" + hash, hash, size, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", hash, size, err
	}
	storagePath, hash, size, err := export.StoreAttachmentFromPathVerified(ctx, r.opts.AttachmentsDir, source, hash, size, r.opts.MaxAttachmentSize)
	if err == nil {
		r.summary.AttachmentsStored++
	}
	return storagePath, hash, size, err
}

func millisTime(ms int64) sql.NullTime {
	if ms <= 0 {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: time.UnixMilli(ms).UTC(), Valid: true}
}
