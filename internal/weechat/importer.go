package weechat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store"
)

const (
	SourceType  = "weechat"
	MessageType = "irc"

	syncType = "import-weechat"
	// participantType names a nick as "<network>:<lowercase nick>".
	participantType = "irc"
	batchSize       = 200
	// settleTime is how long a log must have gone unwritten before its last
	// message is taken as complete: WeeChat flushes a log within two minutes
	// (logger.file.flush_delay) of writing to it.
	settleTime = 3 * time.Minute
)

type ImportOptions struct {
	// LogDir is WeeChat's logger directory.
	LogDir string
	// Me lists every nick the log owner used.
	Me []string
	// Location is the time zone WeeChat ran in.
	Location *time.Location
	// Settled says WeeChat is not writing the logs, so the last message of a
	// log changed within settleTime is imported too.
	Settled bool
	Logger  *slog.Logger
}

type ImportSummary struct {
	Networks         int
	Files            int
	MessagesAdded    int64
	MessagesSkipped  int64
	MessagesDeferred int64
	EventsSkipped    int64
	MalformedLines   int64
}

// Import adds the chat lines the archive lacks, one source per IRC network.
// Archived messages stay as first imported.
func Import(ctx context.Context, st *store.Store, opts ImportOptions) (*ImportSummary, error) {
	summary := &ImportSummary{}
	if opts.Location == nil {
		return summary, errors.New("weechat: a time zone is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	me := map[string]bool{}
	for _, nick := range opts.Me {
		nick = nickKey(nick)
		if nick == "" || strings.ContainsAny(nick, ", \t") {
			return summary, fmt.Errorf("weechat: --me must name one IRC nick, got %q", nick)
		}
		me[nick] = true
	}
	if len(me) == 0 {
		return summary, errors.New("weechat: --me is required")
	}
	entries, err := os.ReadDir(opts.LogDir)
	if err != nil {
		return summary, fmt.Errorf("weechat: read log directory: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	servers := DiscoverNetworks(names)
	var networks []string
	logs := map[string][]logFile{}
	for _, name := range names {
		network, buffer, ok := ParseLogName(name, servers)
		if !ok {
			continue
		}
		if _, seen := logs[network]; !seen {
			networks = append(networks, network)
		}
		logs[network] = append(logs[network], logFile{path: filepath.Join(opts.LogDir, name), buffer: buffer})
	}
	if len(networks) == 0 {
		return summary, fmt.Errorf("weechat: no irc.<network>.<buffer>.weechatlog files in %s", opts.LogDir)
	}
	for _, network := range networks {
		err := st.OwnImport(ctx, func(ctx context.Context) error {
			return importNetwork(ctx, st, network, logs[network], me, strings.TrimLeft(strings.TrimSpace(opts.Me[0]), nickModes), opts, summary)
		})
		if err != nil {
			return summary, err
		}
	}
	return summary, nil
}

type logFile struct{ path, buffer string }

// nickKey folds a nick to the form that identifies it on a network.
func nickKey(nick string) string {
	return strings.ToLower(strings.TrimLeft(strings.TrimSpace(nick), nickModes))
}

func importNetwork(ctx context.Context, st *store.Store, network string, files []logFile, me map[string]bool, owner string, opts ImportOptions, summary *ImportSummary) (retErr error) {
	source, err := st.GetOrCreateSourceContext(ctx, SourceType, network)
	if err != nil {
		return err
	}
	summary.Networks++
	syncID, err := st.StartSyncContext(ctx, source.ID, syncType)
	if err != nil {
		return err
	}
	st = st.ScopedToSync(source.ID, syncID)
	var added, skipped int64
	defer func() {
		// Record the run's outcome and statistics even after an interrupted import.
		cleanup := context.WithoutCancel(ctx)
		summary.MessagesAdded += added
		summary.MessagesSkipped += skipped
		retErr = errors.Join(retErr,
			st.RecomputeConversationStatsContext(cleanup, source.ID),
			st.UpdateSyncCheckpointContext(cleanup, syncID, &store.Checkpoint{MessagesProcessed: added + skipped, MessagesAdded: added}))
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncContext(cleanup, syncID, retErr.Error()))
		} else {
			retErr = st.CompleteSyncContext(cleanup, syncID, "")
		}
	}()
	// Confirmed nicks also mark messages archived before a nick was named.
	for nick := range me {
		if err := st.AddAccountIdentityContext(ctx, source.ID, network+":"+nick, "explicit-me"); err != nil {
			return fmt.Errorf("weechat: confirm nick %s: %w", nick, err)
		}
	}
	type participant struct {
		id    int64
		named bool
	}
	participants := map[string]participant{}
	resolve := func(nick, name string) (int64, error) {
		key := nickKey(nick)
		if known, ok := participants[key]; ok && (name == "" || known.named) {
			return known.id, nil
		}
		id, err := st.EnsureParticipantByIdentifierContext(ctx, participantType, network+":"+key, name)
		if err != nil {
			return 0, err
		}
		participants[key] = participant{id: id, named: name != ""}
		return id, nil
	}
	// The logs are the owner's view, so the owner belongs to every
	// conversation, under the first --me nick where none of them spoke.
	ownerID, err := resolve(owner, owner)
	if err != nil {
		return err
	}
	for _, file := range files {
		conversation := store.ConversationPersistData{
			SourceConversationID: "irc:" + network + "/" + file.buffer,
			ConversationType:     "direct_chat", Title: file.buffer, PreserveExistingParticipants: true,
		}
		if IsChannel(file.buffer) {
			conversation.ConversationType = "channel"
		}
		direct := conversation.ConversationType == "direct_chat"
		var peer int64
		if direct {
			if peer, err = resolve(file.buffer, ""); err != nil {
				return fmt.Errorf("weechat: %s: %w", filepath.Base(file.path), err)
			}
		}
		// A private chat has two sides, so a line not from the buffer's nick
		// is the owner's, named by --me yet or not: it is addressed to the
		// peer, and the peer's lines to the nick the owner last used there.
		// Recipients therefore depend on the log alone and never go stale.
		type entry struct {
			line   Line
			sender int64
			fromMe bool
			to     int64
			toName string
		}
		speakers := map[int64]bool{}
		confirmed := false
		var lastOwn int64
		var lastOwnName string
		pending := make([]entry, 0, batchSize)
		flush := func() error {
			ids := make([]string, len(pending))
			for i, item := range pending {
				ids[i] = item.line.ID
			}
			existing, err := st.MessageExistsBatchContext(ctx, source.ID, ids)
			if err != nil {
				return err
			}
			batch := make([]*store.MessagePersistData, 0, len(pending))
			for _, item := range pending {
				line := item.line
				if _, ok := existing[line.ID]; ok {
					continue
				}
				chat := conversation
				chat.Participants = []store.ConversationParticipantRef{{ParticipantID: item.sender, Role: "member"}}
				recipients := []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{item.sender}, DisplayNames: []string{line.Nick}}}
				if item.to != 0 {
					chat.Participants = append(chat.Participants, store.ConversationParticipantRef{ParticipantID: item.to, Role: "member"})
					recipients = append(recipients, store.RecipientSet{Type: "to", ParticipantIDs: []int64{item.to}, DisplayNames: []string{item.toName}})
				}
				snippet := textcut.PrefixRunes(line.Text, 200)
				batch = append(batch, &store.MessagePersistData{
					Message: &store.Message{
						SourceID: source.ID, SourceMessageID: line.ID, MessageType: MessageType,
						SentAt:   sql.NullTime{Time: line.SentAt, Valid: true},
						SenderID: sql.NullInt64{Int64: item.sender, Valid: true}, IsFromMe: item.fromMe,
						// The log does not say who the owner is; --me does.
						IdentityDerivedIsFromMe: item.fromMe,
						Snippet:                 sql.NullString{String: snippet, Valid: true}, SizeEstimate: int64(len(line.Text)),
					},
					Conversation:   &chat,
					BodyText:       sql.NullString{String: line.Text, Valid: true},
					Recipients:     recipients,
					IndexStoredFTS: true,
				})
			}
			if len(batch) > 0 {
				if _, err := st.PersistMessagesContext(ctx, batch); err != nil {
					return err
				}
			}
			added += int64(len(batch))
			skipped += int64(len(pending) - len(batch))
			pending = pending[:0]
			return nil
		}
		stats, err := readFile(ctx, file, network, opts, func(line Line) error {
			sender, err := resolve(line.Nick, line.Nick)
			if err != nil {
				return err
			}
			item := entry{line: line, sender: sender, fromMe: me[nickKey(line.Nick)]}
			speakers[sender] = true
			confirmed = confirmed || item.fromMe
			if direct && sender != peer {
				item.to, item.toName = peer, file.buffer
				lastOwn, lastOwnName = sender, line.Nick
			} else if direct && lastOwn != 0 {
				item.to, item.toName = lastOwn, lastOwnName
			}
			pending = append(pending, item)
			if len(pending) == batchSize {
				return flush()
			}
			return nil
		})
		summary.EventsSkipped += stats.Events
		summary.MalformedLines += stats.Malformed
		summary.MessagesDeferred += stats.Deferred
		if err == nil {
			err = flush()
		}
		if err == nil {
			var convID int64
			var reconcile bool
			if len(speakers) > 0 {
				convID, err = st.EnsureConversationWithTypeContext(ctx, source.ID, conversation.SourceConversationID, conversation.ConversationType, conversation.Title)
				reconcile = err == nil
			} else {
				// Reconcile an already-archived conversation even when this
				// run deferred every message, without creating empty rooms for
				// logs that have never been archived.
				convID, reconcile, err = st.LookupConversationIDContext(ctx, source.ID, conversation.SourceConversationID)
			}
			if err == nil && reconcile {
				// The members follow from the whole log, archived senders, and
				// --me, so they are reconciled on every run: everyone who spoke
				// (including messages archived earlier and deferred on a live run),
				// the peer of a private chat, and the owner, under the first --me
				// nick where none of the owner's named nicks spoke.
				if direct {
					speakers[peer] = true
					// A peer who never spoke is known by the buffer's name alone.
					if !participants[nickKey(file.buffer)].named {
						_, err = resolve(file.buffer, file.buffer)
					}
				}
				if err == nil {
					err = setMembers(ctx, st, convID, speakers, confirmed, ownerID)
				}
			}
		}
		if err != nil {
			return fmt.Errorf("weechat: %s: %w", filepath.Base(file.path), err)
		}
		summary.Files++
		opts.Logger.Info("weechat: log imported", "network", network, "buffer", file.buffer)
	}
	return nil
}

// setMembers reconciles conversation membership against observed speakers plus
// any senders who already have archived messages, adding ownerID as fallback
// only when neither observed nor archived messages include a confirmed owner.
func setMembers(ctx context.Context, st *store.Store, conversationID int64, ids map[int64]bool, confirmed bool, ownerID int64) error {
	archived, err := st.ConversationMessageSendersContext(ctx, conversationID)
	if err != nil {
		return err
	}
	for _, sender := range archived {
		ids[sender.ParticipantID] = true
		if sender.HasFromMe {
			confirmed = true
		}
	}
	if !confirmed {
		ids[ownerID] = true
	}
	current, err := st.ConversationParticipantsContext(ctx, conversationID)
	if err != nil {
		return err
	}
	same := len(current) == len(ids)
	for _, member := range current {
		same = same && ids[member.ParticipantID]
	}
	if same {
		return nil
	}
	members := make([]store.ConversationParticipantRef, 0, len(ids))
	for _, member := range slices.Sorted(maps.Keys(ids)) {
		members = append(members, store.ConversationParticipantRef{ParticipantID: member, Role: "member"})
	}
	return st.ReplaceConversationParticipantsContext(ctx, conversationID, members)
}

func readFile(ctx context.Context, file logFile, network string, opts ImportOptions, yield func(Line) error) (stats Stats, retErr error) {
	f, err := os.Open(file.path)
	if err != nil {
		return stats, err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return stats, err
	}
	growing := !opts.Settled && time.Since(info.ModTime()) < settleTime
	// What WeeChat writes while the log is read was not there when its age
	// was checked: it waits for a later run.
	return ReadLog(ctx, io.LimitReader(f, info.Size()), network, file.buffer, opts.Location, growing, yield)
}
