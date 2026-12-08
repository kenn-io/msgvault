package weechat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	SourceType  = "weechat"
	MessageType = "irc"

	syncType = "import-weechat"
	// participantType names a nick as "<network>:<lowercase nick>".
	participantType = "irc"
	batchSize       = 200
)

type ImportOptions struct {
	// LogDir is WeeChat's logger directory.
	LogDir string
	// Me lists every nick the log owner used.
	Me []string
	// Location is the time zone WeeChat ran in.
	Location *time.Location
	Logger   *slog.Logger
}

type ImportSummary struct {
	Networks        int
	Files           int
	MessagesAdded   int64
	MessagesSkipped int64
	EventsSkipped   int64
	MalformedLines  int64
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
	var servers []string
	for _, entry := range entries {
		if server, ok := ServerLogName(entry.Name()); ok {
			servers = append(servers, server)
		}
	}
	var networks []string
	logs := map[string][]logFile{}
	for _, entry := range entries {
		network, buffer, ok := ParseLogName(entry.Name(), servers)
		if !ok || entry.IsDir() {
			continue
		}
		if _, seen := logs[network]; !seen {
			networks = append(networks, network)
		}
		logs[network] = append(logs[network], logFile{path: filepath.Join(opts.LogDir, entry.Name()), buffer: buffer})
	}
	if len(networks) == 0 {
		return summary, fmt.Errorf("weechat: no irc.<network>.<buffer>.weechatlog files in %s", opts.LogDir)
	}
	for _, network := range networks {
		if err := importNetwork(ctx, st, network, logs[network], me, strings.TrimLeft(strings.TrimSpace(opts.Me[0]), nickModes), opts, summary); err != nil {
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
		pending := make([]Line, 0, batchSize)
		flush := func() error {
			ids := make([]string, len(pending))
			for i, line := range pending {
				ids[i] = line.ID
			}
			existing, err := st.MessageExistsBatchContext(ctx, source.ID, ids)
			if err != nil {
				return err
			}
			batch := make([]*store.MessagePersistData, 0, len(pending))
			for _, line := range pending {
				if _, ok := existing[line.ID]; ok {
					continue
				}
				sender, err := resolve(line.Nick, line.Nick)
				if err != nil {
					return err
				}
				fromMe := me[nickKey(line.Nick)]
				chat := conversation
				chat.Participants = []store.ConversationParticipantRef{{ParticipantID: sender, Role: "member"}}
				recipients := []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{line.Nick}}}
				// A private chat has two sides, so a line not from the buffer's
				// nick is the owner's, confirmed by --me yet or not.
				other, otherName := ownerID, owner
				if fromMe {
					other = sender // the owner is already there, under this nick
				}
				if chat.ConversationType == "direct_chat" {
					peer, err := resolve(file.buffer, "")
					if err != nil {
						return err
					}
					if peer != sender {
						other, otherName = peer, file.buffer
					} else if fromMe {
						otherName = line.Nick // a query with one of the owner's own nicks
					}
					recipients = append(recipients, store.RecipientSet{Type: "to", ParticipantIDs: []int64{other}, DisplayNames: []string{otherName}})
				}
				if other != sender {
					chat.Participants = append(chat.Participants, store.ConversationParticipantRef{ParticipantID: other, Role: "member"})
				}
				snippet := textutil.PrefixRunes(line.Text, 200)
				batch = append(batch, &store.MessagePersistData{
					Message: &store.Message{
						SourceID: source.ID, SourceMessageID: line.ID, MessageType: MessageType,
						SentAt:   sql.NullTime{Time: line.SentAt, Valid: true},
						SenderID: sql.NullInt64{Int64: sender, Valid: true}, IsFromMe: fromMe,
						// The log does not say who the owner is; --me does.
						IdentityDerivedIsFromMe: fromMe,
						Snippet:                 sql.NullString{String: snippet, Valid: true}, SizeEstimate: int64(len(line.Text)),
					},
					Conversation: &chat,
					BodyText:     sql.NullString{String: line.Text, Valid: true},
					Recipients:   recipients,
					FTS:          &store.FTSDoc{Body: line.Text},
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
		stats, err := readFile(ctx, file, network, opts.Location, func(line Line) error {
			pending = append(pending, line)
			if len(pending) == batchSize {
				return flush()
			}
			return nil
		})
		summary.EventsSkipped += stats.Events
		summary.MalformedLines += stats.Malformed
		if err == nil {
			err = flush()
		}
		if err != nil {
			return fmt.Errorf("weechat: %s: %w", filepath.Base(file.path), err)
		}
		// A peer who never spoke is known by the buffer's name alone.
		if peer, ok := participants[nickKey(file.buffer)]; ok && !peer.named && conversation.ConversationType == "direct_chat" {
			if _, err := resolve(file.buffer, file.buffer); err != nil {
				return fmt.Errorf("weechat: %s: %w", filepath.Base(file.path), err)
			}
		}
		summary.Files++
		opts.Logger.Info("weechat: log imported", "network", network, "buffer", file.buffer)
	}
	return nil
}

func readFile(ctx context.Context, file logFile, network string, loc *time.Location, yield func(Line) error) (stats Stats, retErr error) {
	f, err := os.Open(file.path)
	if err != nil {
		return stats, err
	}
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	return ReadLog(ctx, f, network, file.buffer, loc, yield)
}
