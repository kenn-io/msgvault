package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/sweep/ledger"
)

// CommitmentQuery selects unread messages or, with neither MessageIDs nor
// Since, messages with open promises.
type CommitmentQuery struct {
	// Since selects messages sent from this time on that no sweep has read
	// since their text last changed.
	Since time.Time
	// MessageIDs selects those of these messages that are still unread.
	MessageIDs []int64
	// Now decides whether a snoozed promise is open again.
	Now time.Time
}

// CommitmentMessage is one live message with the promises already read from it.
// It names no counterparty: who a promise involves depends on current identity
// links, so readers work that out each time.
type CommitmentMessage struct {
	LoopMessage

	ConversationType string
	GroupChat        bool
	Promises         []peoplesweep.CommitmentPromise
}

// CommitmentMessagesContext yields unread messages newest first, or messages
// with open promises oldest first.
func (s *Store) CommitmentMessagesContext(ctx context.Context, q CommitmentQuery) iter.Seq2[CommitmentMessage, error] {
	return func(yield func(CommitmentMessage, error) bool) {
		owners, err := s.loopOwnerIdentities(ctx)
		var rows []CommitmentMessage
		if err == nil {
			rows, err = s.commitmentRows(ctx, q)
		}
		if err != nil {
			yield(CommitmentMessage{}, err)
			return
		}
		for start := 0; start < len(rows); start += loopChunkConversations {
			chunk, err := s.hydrateCommitments(ctx, rows[start:min(start+loopChunkConversations, len(rows))], owners)
			if err != nil {
				yield(CommitmentMessage{}, err)
				return
			}
			for _, m := range chunk {
				if !yield(m, nil) {
					return
				}
			}
		}
	}
}

func (s *Store) commitmentRows(ctx context.Context, q CommitmentQuery) ([]CommitmentMessage, error) {
	live := `(m.list_id IS NULL OR m.list_id = '') AND ` + FullMessageWhere("m") + ` AND ` + s.loopLiveMessageSQL()
	sent := dbcore.TimeKey(s.IsPostgreSQL(), "m.sent_at")
	var query string
	var args []any
	if unread := len(q.MessageIDs) > 0 || !q.Since.IsZero(); unread {
		selected := sent + ` >= ` + dbcore.TimeKey(s.IsPostgreSQL(), "?")
		if len(q.MessageIDs) > 0 {
			var marks string
			marks, args = sortedIDPlaceholders(q.MessageIDs)
			selected = `m.id IN (` + marks + `)`
		} else {
			args = append(args, s.dialect.TimestampParam(q.Since))
		}
		query = `SELECT m.id, c.id, c.conversation_type, '[]' FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			JOIN sources src ON src.id = m.source_id
			WHERE ` + selected + ` AND c.conversation_type IN ('email_thread', 'direct_chat') AND ` + live + `
				AND NOT EXISTS (SELECT 1 FROM message_commitments mc WHERE mc.message_id = m.id)
			ORDER BY ` + sent + ` DESC, m.id DESC`
	} else {
		query = `SELECT m.id, c.id, c.conversation_type, mc.promises FROM message_commitments mc
			JOIN messages m ON m.id = mc.message_id
			JOIN conversations c ON c.id = m.conversation_id
			JOIN sources src ON src.id = m.source_id
			LEFT JOIN commitment_decisions d ON d.message_id = m.id
			WHERE mc.promises <> '[]' AND c.conversation_type IN ('email_thread', 'direct_chat')
				AND (d.message_id IS NULL OR (d.state = 'snoozed' AND ` + dbcore.TimeKey(s.IsPostgreSQL(), "d.snoozed_until") + ` <= ` + dbcore.TimeKey(s.IsPostgreSQL(), "?") + `))
				AND ` + live + `
			ORDER BY ` + sent + `, m.id`
		args = append(args, s.dialect.TimestampParam(q.Now))
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list commitment messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []CommitmentMessage
	for rows.Next() {
		var m CommitmentMessage
		var promises string
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.ConversationType, &promises); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(promises), &m.Promises); err != nil {
			return nil, fmt.Errorf("decode promises of message %d: %w", m.ID, err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) hydrateCommitments(ctx context.Context, rows []CommitmentMessage, owners loopOwners) ([]CommitmentMessage, error) {
	ids := make([]int64, len(rows))
	var direct []int64
	for i, m := range rows {
		ids[i] = m.ID
		if m.ConversationType == string(MessageExportConversationDirectChat) {
			direct = append(direct, m.ConversationID)
		}
	}
	messages, err := s.loopMessages(ctx, ids, owners)
	if err != nil {
		return nil, err
	}
	groups, err := s.loopGroupChats(ctx, direct, owners)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]LoopMessage, len(messages))
	for _, m := range messages {
		byID[m.ID] = m
	}
	out := make([]CommitmentMessage, 0, len(rows))
	for _, row := range rows {
		if message, ok := byID[row.ID]; ok {
			row.LoopMessage, row.GroupChat = message, groups[row.ConversationID]
			out = append(out, row)
		}
	}
	return out, nil
}

// SaveCommitmentReads records what a sweep read from each message, including
// messages with no promise, so no later sweep reads them again. A message
// whose text changed during the provider call is left unread.
func (s *Store) SaveCommitmentReads(ctx context.Context, reads []peoplesweep.CommitmentRead) error {
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		for _, read := range reads {
			var body sql.NullString
			// The lock makes a concurrent edit wait, and its trigger then removes this row.
			err := tx.QueryRowContext(ctx, `SELECT body_text FROM message_bodies WHERE message_id = ?`+s.dialect.SelectForUpdate(), read.MessageID).Scan(&body)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("check commitment message %d: %w", read.MessageID, err)
			}
			if CommitmentBodyHash(body.String) != read.BodySHA256 {
				continue
			}
			promises := read.Promises
			if promises == nil {
				promises = []peoplesweep.CommitmentPromise{}
			}
			encoded, err := json.Marshal(promises)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO message_commitments(message_id, promises) VALUES (?, ?)
				ON CONFLICT (message_id) DO UPDATE SET promises = excluded.promises`, read.MessageID, string(encoded)); err != nil {
				return fmt.Errorf("save promises of message %d: %w", read.MessageID, err)
			}
		}
		return nil
	})
}

// CommitmentBodyHash identifies the exact text a sweep read.
func CommitmentBodyHash(body string) string {
	digest := sha256.Sum256([]byte(body))
	return hex.EncodeToString(digest[:])
}

// SetCommitmentDecisionContext marks a message's promises done, snoozed, or
// open. It reports false when no promise was read from the message.
func (s *Store) SetCommitmentDecisionContext(ctx context.Context, messageID int64, state string, until *time.Time) (bool, error) {
	found := false
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM message_commitments
			WHERE message_id = ? AND promises <> '[]')`, messageID).Scan(&found); err != nil || !found {
			return err
		}
		if state == LoopStateOpen {
			_, err := tx.ExecContext(ctx, `DELETE FROM commitment_decisions WHERE message_id = ?`, messageID)
			return err
		}
		var deadline any
		if until != nil {
			deadline = s.dialect.TimestampParam(until.UTC())
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO commitment_decisions(message_id, state, snoozed_until) VALUES (?, ?, ?)
			ON CONFLICT (message_id) DO UPDATE SET state = excluded.state, snoozed_until = excluded.snoozed_until`,
			messageID, state, deadline)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("store commitment decision: %w", err)
	}
	return found, nil
}

// TrackedPersonIDsContext lists the people a sweep may read messages for.
func (s *Store) TrackedPersonIDsContext(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT person_id FROM person_tracking ORDER BY person_id`)
	if err != nil {
		return nil, fmt.Errorf("list tracked people: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return scanInt64Rows(rows)
}

// ReserveCommitmentBudget counts one provider call against the same limits as
// the rest of the sweep before it is sent.
func (s *Store) ReserveCommitmentBudget(ctx context.Context, r peoplesweep.CommitmentReservation) error {
	const usage = `SELECT b.status, b.reserved_requests, b.reserved_input_tokens, b.reserved_output_tokens,
			b.reserved_cost_micro_usd, b.actual_requests, b.actual_input_tokens,
			b.actual_output_tokens, b.actual_cost_micro_usd
		FROM person_sweep_batches b JOIN person_sweep_attempts a ON a.id = b.attempt_id WHERE a.run_id = ?`
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_sweep_daily_usage (utc_day, updated_at)
			VALUES (?, `+s.dialect.Now()+`) ON CONFLICT (utc_day) DO NOTHING`, r.UTCDate); err != nil {
			return err
		}
		bound := s.coreTx(tx)
		day, err := ledger.LockDailyUsage(ctx, bound, r.UTCDate)
		if err != nil {
			return err
		}
		run, err := ledger.BudgetUsage(ctx, bound, usage, r.RunID)
		if err != nil {
			return err
		}
		if run, err = run.Add(r.RunUsage); err != nil {
			return err
		}
		person, err := ledger.BudgetUsage(ctx, bound, usage+` AND a.person_id = ?`, r.RunID, r.PersonID)
		if err != nil {
			return err
		}
		if person, err = person.Add(r.PersonUsage); err != nil {
			return err
		}
		// One call too large for a person's share must not look like a spent run.
		shared := r.Budget
		shared.MaxRequestsPerPerson = math.MaxInt
		shared.MaxInputTokensPerPerson, shared.MaxOutputTokensPerPerson = math.MaxInt64, math.MaxInt64
		if err := shared.CheckReservation(peoplesweep.Usage{}, run, day, r.Estimate); err != nil {
			return err
		}
		if r.Budget.CheckReservation(person, run, day, r.Estimate) != nil {
			return peoplesweep.ErrPersonBudgetExceeded
		}
		return ledger.AdjustDailyUsage(ctx, bound, r.UTCDate, r.Estimate, peoplesweep.Usage{})
	})
	if err != nil {
		return fmt.Errorf("reserve commitment budget: %w", err)
	}
	return nil
}

// SettleCommitmentBudget replaces a reservation with what the call used.
func (s *Store) SettleCommitmentBudget(ctx context.Context, utcDate string, reserved, actual peoplesweep.Usage) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		return ledger.AdjustDailyUsage(ctx, s.coreTx(tx), utcDate, reserved.Negate(), actual)
	})
}

// SettleCommitmentRunBudget settles the daily budget before reporting usage
// on the run. Takeover can update both rows in either order across attempts.
// A failure after settlement can leave history short by this call, but the
// budget is correct. Even a run finished by takeover owns its calls.
func (s *Store) SettleCommitmentRunBudget(ctx context.Context, r peoplesweep.CommitmentReservation, actual peoplesweep.Usage) error {
	if err := s.SettleCommitmentBudget(ctx, r.UTCDate, r.Estimate, actual); err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		result, err := tx.ExecContext(ctx, `UPDATE person_sweep_runs SET
			actual_requests = actual_requests + ?,
			actual_input_tokens = actual_input_tokens + ?,
			actual_output_tokens = actual_output_tokens + ?,
			actual_cost_micro_usd = actual_cost_micro_usd + ?
			WHERE id = ?`, actual.Requests, actual.InputTokens, actual.OutputTokens, actual.EstimatedCostMicroUSD, r.RunID)
		if err != nil {
			return fmt.Errorf("record commitment run usage: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count updated commitment runs: %w", err)
		}
		if changed != 1 {
			return errors.New("record commitment run usage: sweep run is missing")
		}
		return nil
	})
}
