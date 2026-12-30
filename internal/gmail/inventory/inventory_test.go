package inventory

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/gmailtest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func inventoryOptions(id int64) Options {
	return Options{SourceID: id, Limit: 100, MaxMessages: 1000, MaxPages: 100}
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventorySets(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		local, remote, missing, extra []string
		shared                        int
	}{
		{name: "identical", local: []string{"a", "b"}, remote: []string{"b", "a"}, shared: 2},
		{name: "remote_only", local: []string{"a"}, remote: []string{"a", "b"}, missing: []string{"b"}, shared: 1},
		{name: "local_only", local: []string{"a", "d"}, remote: []string{"a"}, extra: []string{"d"}, shared: 1},
		{name: "equal_counts_different_sets", local: []string{"a", "b", "d"}, remote: []string{"a", "b", "c"}, missing: []string{"c"}, extra: []string{"d"}, shared: 2},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
			require.NoError(err)
			other, err := st.GetOrCreateSource(sourceTypeGmail, "other@example.test")
			require.NoError(err)
			for _, id := range tc.local {
				gmailtest.Message(t, st, source.ID, id)
			}
			gmailtest.Message(t, st, other.ID, "c") // Must not hide the missing identity in selected source.
			var paths []string
			factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
				paths = append(paths, req.URL.Path)
				switch req.URL.Path {
				case "/gmail/v1/users/me/profile":
					return gmailtest.Profile("100"), nil
				case "/gmail/v1/users/me/messages":
					assert.Equal("true", req.URL.Query().Get("includeSpamTrash"))
					assert.Equal("500", req.URL.Query().Get("maxResults"))
					assert.False(req.URL.Query().Has("q"))
					assert.False(req.URL.Query().Has("labelIds"))
					return gmailtest.Page(tc.remote, "")
				default:
					return "", fmt.Errorf("forbidden inventory request %s", req.URL.Path)
				}
			})

			runID, runErr := st.StartSyncContext(t.Context(), source.ID, "full")
			require.NoError(runErr)
			require.NoError(st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: runID, SourceMessageID: "pending", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "fetch", ErrorMessage: "synthetic acquisition failure"}))
			if len(tc.local) > 0 {
				ids, lookupErr := st.MessageExistsBatchContext(t.Context(), source.ID, tc.local)
				require.NoError(lookupErr)
				require.NoError(st.UpsertMessageRaw(ids[tc.local[0]], []byte("From: sender@example.test\r\n\r\nSynthetic body")))
			}
			before := inventoryArchiveState(t, st)
			result, err := Collect(t.Context(), st, factory, inventoryOptions(source.ID))
			require.NoError(err)
			assert.Equal("complete", result.Status)
			assert.True(result.RemoteComplete)
			assert.True(result.LocalComplete)
			require.NotNil(result.RemoteOnly)
			require.NotNil(result.LocalNotObserved)
			assert.ElementsMatch(tc.missing, result.RemoteOnly.IDs)
			assert.ElementsMatch(tc.extra, result.LocalNotObserved.IDs)
			assert.Equal(len(tc.local), result.LocalCount)
			assert.Equal(len(tc.remote), result.RemoteCount)
			assert.Equal(tc.shared, result.SharedCount)
			assert.Equal([]string{"/gmail/v1/users/me/profile", "/gmail/v1/users/me/messages", "/gmail/v1/users/me/profile"}, paths)
			assert.Equal(before, inventoryArchiveState(t, st), "diagnosis must not mutate archived rows or ledger")
		})
	}
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventoryPagination(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		mode                         string
		maxPages, maxMessages, limit int
		status, reason               string
		pages                        int
	}{
		{"complete_with_empty_middle_and_duplicates", "complete", 10, 10, 1, "complete", "pagination_finished", 3},
		{"page_limit", "complete", 1, 10, 1, "partial", "page_limit", 1},
		{"message_limit", "complete", 10, 1, 1, "partial", "message_limit", 3},
		{"first_page_failure", "first_error", 10, 10, 1, "partial", "page_failed", 0},
		{"later_page_failure", "error", 10, 10, 1, "partial", "page_failed", 1},
		{"malformed_json", "decode", 10, 10, 1, "partial", "page_failed", 1},
		{"empty_id", "empty_id", 10, 10, 1, "partial", "invalid_message_id", 2},
		{"repeated_token_cycle", "cycle", 10, 10, 1, "partial", "repeated_page_token", 3},
		{"mailbox_changed", "churn", 10, 10, 1, "inconclusive", "mailbox_changed_or_history_unknown", 3},
		{"summary_only", "complete", 10, 10, 0, "complete", "pagination_finished", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
			require.NoError(err)
			gmailtest.Message(t, st, source.ID, "local-only")
			profiles := 0
			var tokens []string
			factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
				if strings.HasSuffix(req.URL.Path, "/profile") {
					profiles++
					if tc.mode == "churn" && profiles == 2 {
						return gmailtest.Profile("101"), nil
					}
					return gmailtest.Profile("100"), nil
				}
				require.True(strings.HasSuffix(req.URL.Path, "/messages"))
				token := req.URL.Query().Get("pageToken")
				tokens = append(tokens, token)
				if tc.mode == "first_error" || tc.mode == "error" && token == "second" {
					return "", errors.New("synthetic provider unavailable")
				}
				if tc.mode == "decode" && token == "second" {
					return "{", nil
				}
				if tc.mode == "empty_id" && token == "second" {
					return gmailtest.Page([]string{""}, "")
				}
				switch token {
				case "":
					return gmailtest.Page([]string{"b"}, "second")
				case "second":
					return gmailtest.Page(nil, "third")
				case "third":
					if tc.mode == "cycle" {
						return gmailtest.Page(nil, "second")
					}
					return gmailtest.Page([]string{"a", "b"}, "")
				default:
					return "", errors.New("unexpected token")
				}
			})
			opts := inventoryOptions(source.ID)
			opts.MaxPages = tc.maxPages
			opts.MaxMessages = tc.maxMessages
			opts.Limit = tc.limit
			result, err := Collect(t.Context(), st, factory, opts)
			if tc.status == "complete" {
				require.NoError(err)
			} else {
				require.Error(err)
			}
			assert.Equal(tc.status, result.Status)
			assert.Equal(tc.reason, result.Reason)
			assert.Equal(tc.pages, result.Pages)
			if tc.status == "complete" {
				assert.True(result.RemoteComplete)
				assert.Equal(2, result.RemoteCount)
				assert.Equal(1, result.DuplicateObservations)
				assert.Equal([]string{"", "second", "third"}, tokens)
				assert.Equal(2, result.RemoteOnly.Count)
				assert.Equal(2-tc.limit, result.RemoteOnly.Omitted)
				if tc.limit == 1 {
					assert.Equal([]string{"a"}, result.RemoteOnly.IDs)
				}
				require.NotNil(result.LocalNotObserved)
				assert.Equal(1, result.LocalNotObserved.Count)
			} else {
				assert.Nil(result.LocalNotObserved, "incomplete or changed mailbox cannot establish remote absence")
				assert.Equal(1, result.LocalUnassessed)
			}
			var out bytes.Buffer
			require.NoError(Write(&out, result, true))
			var decoded Result
			require.NoError(json.Unmarshal(out.Bytes(), &decoded))
			assert.Equal(result, decoded)
			assert.NotContains(out.String(), "synthetic provider unavailable")
		})
	}
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventoryCancellation(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
	require.NoError(err)
	gmailtest.Message(t, st, source.ID, "unseen-local")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
		if strings.HasSuffix(req.URL.Path, "/profile") {
			return gmailtest.Profile("100"), nil
		}
		if req.URL.Query().Get("pageToken") == "" {
			return gmailtest.Page([]string{"observed"}, "second")
		}
		// Cancellation is triggered by reaching the second request, independent of
		// how long the runner took to get here.
		cancel()
		<-req.Context().Done()
		return "", req.Context().Err()
	})
	result, err := Collect(ctx, st, factory, inventoryOptions(source.ID))
	require.ErrorIs(err, context.Canceled)
	assert.Equal("partial", result.Status)
	assert.False(result.RemoteComplete)
	assert.Equal(1, result.RemoteCount)
	assert.Nil(result.LocalNotObserved)
	assert.Equal(1, result.LocalUnassessed)
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventoryScopeAndConcurrentAcquisition(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
	require.NoError(err)
	hidden := gmailtest.Message(t, st, source.ID, "hidden")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`), hidden)
	require.NoError(err)
	historical := gmailtest.Message(t, st, source.ID, "retained")
	require.NoError(st.MarkMessagesDeletedBatch(t.Context(), source.ID, []string{"retained"}))
	require.Positive(historical)
	archive := gmailtest.Message(t, st, source.ID, "msgvault-archive:42:old")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id, original_source_message_id) VALUES (?,?)`), archive, "old")
	require.NoError(err)
	// The diagnostic has finished its local snapshot before provider I/O. A real
	// concurrent write must not retroactively change that copied local set.
	factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
		if strings.HasSuffix(req.URL.Path, "/profile") {
			return gmailtest.Profile("100"), nil
		}
		gmailtest.Message(t, st, source.ID, "arriving")
		return gmailtest.Page([]string{"hidden", "spam", "trash", "arriving"}, "")
	})
	result, err := Collect(t.Context(), st, factory, inventoryOptions(source.ID))
	require.NoError(err)
	assert.Equal(2, result.LocalCount)
	assert.Equal(1, result.IncludedHidden)
	assert.Equal(1, result.ExcludedArchiveOnly)
	assert.Equal([]string{"arriving", "spam", "trash"}, result.RemoteOnly.IDs)
	assert.Equal([]string{"retained"}, result.LocalNotObserved.IDs)
	assert.Contains(result.Caveats[0], "syncing, deleting messages or changing accounts")
	var human bytes.Buffer
	require.NoError(Write(&human, result, false))
	assert.Contains(human.String(), "excluded historical messages from merged accounts: 1; included hidden messages: 1")
	exists, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"arriving"})
	require.NoError(err)
	assert.Len(exists, 1)
}

func TestGmailInventoryLocalFailures(t *testing.T) {
	for _, tc := range []string{"missing_source", "not_gmail", "history_only", "merged", "local_limit", "sql_error", "invalid_local_id", "canceled"} {
		t.Run(tc, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			kind := "gmail"
			if tc == "not_gmail" {
				kind = "mbox"
			}
			source, err := st.GetOrCreateSource(kind, "inventory@example.test")
			require.NoError(err)
			opts := inventoryOptions(source.ID)
			ctx := t.Context()
			switch tc {
			case "missing_source":
				opts.SourceID = 9999999
			case "history_only":
				_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO source_settings(source_id, history_only) VALUES (?, TRUE)`), source.ID)
				require.NoError(err)
			case "merged":
				into, createErr := st.GetOrCreateSource(sourceTypeGmail, "destination@example.test")
				require.NoError(createErr)
				_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: source.ID, IntoSourceID: into.ID})
				require.NoError(err)
			case "local_limit":
				opts.MaxMessages = 1
				gmailtest.Message(t, st, source.ID, "a")
				gmailtest.Message(t, st, source.ID, "b")
			case "sql_error":
				_, err = st.DB().ExecContext(ctx, `ALTER TABLE source_merge_archive_only_messages RENAME TO inventory_broken_table`)
				require.NoError(err)
			case "invalid_local_id":
				gmailtest.Message(t, st, source.ID, "")
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			called := false
			result, err := Collect(ctx, st, func(context.Context, *store.Source) (gmail.API, error) {
				called = true
				return nil, errors.New("must not reach provider")
			}, opts)
			require.Error(err)
			assert.Equal("inconclusive", result.Status)
			assert.False(result.LocalComplete)
			assert.False(called)
			assert.Nil(result.RemoteOnly)
			assert.Nil(result.LocalNotObserved)
		})
	}
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventoryHumanOutputPreservesJSON(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, explanation string
		maxPages                          int
	}{
		{"complete", "complete", "pagination_finished", "all Gmail pages read", 10},
		{"partial", "partial", "page_limit", "reached --max-pages", 1},
		{"inconclusive", "inconclusive", "mailbox_changed_or_history_unknown", "Gmail changed during listing or its mailbox change marker is unavailable", 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
			require.NoError(err)
			gmailtest.Message(t, st, source.ID, "retained")
			profiles := 0
			factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
				if strings.HasSuffix(req.URL.Path, "/profile") {
					profiles++
					if tc.name == "inconclusive" && profiles == 2 {
						return gmailtest.Profile("101"), nil
					}
					return gmailtest.Profile("100"), nil
				}
				if tc.name == "partial" {
					return gmailtest.Page([]string{"remote"}, "next")
				}
				return gmailtest.Page([]string{"remote"}, "")
			})
			opts := inventoryOptions(source.ID)
			opts.MaxPages = tc.maxPages
			result, err := Collect(t.Context(), st, factory, opts)
			if tc.status == "complete" {
				require.NoError(err)
			} else {
				require.Error(err)
			}
			assert.Equal(tc.status, result.Status)
			assert.Equal(tc.reason, result.Reason)
			before, err := json.Marshal(result)
			require.NoError(err)
			var human bytes.Buffer
			require.NoError(Write(&human, result, false))
			assert.Contains(human.String(), fmt.Sprintf("Gmail inventory for source %d: %s (%s)\n", source.ID, tc.status, tc.explanation))
			assert.NotContains(human.String(), tc.reason)
			assert.Contains(human.String(), "Local present, not observed in Gmail (may be retained history)")
			assert.NotContains(human.String(), "Local-only IDs may be legitimate retained history.")
			assert.Contains(human.String(), "Matching message IDs do not verify saved original emails, attachments, extracted message data, search indexes or stored files.")
			assert.Contains(human.String(), "Archived message IDs: 1 (collection complete: true); Gmail IDs observed: 1")
			assert.NotContains(human.String(), "rows")
			assert.NotContains(human.String(), "identities")
			assert.NotContains(human.String(), "projections")
			assert.NotContains(human.String(), "FTS")
			if tc.status != "complete" {
				assert.Contains(human.String(), "Archived message IDs with unknown Gmail presence: 1")
			}
			assert.Contains(result.Scope, "Gmail messages, including Spam and Trash")
			assert.Contains(result.Scope, "hidden messages and those deleted from Gmail")
			assert.Contains(result.Scope, "history retained only from merged accounts is excluded")
			assert.NotContains(result.Scope, "canonical identities")
			assert.NotContains(result.Scope, "rows")
			var machine bytes.Buffer
			require.NoError(Write(&machine, result, true))
			var decoded Result
			require.NoError(json.Unmarshal(machine.Bytes(), &decoded))
			assert.Equal(result, decoded)
			assert.Equal(tc.reason, decoded.Reason, "JSON keeps the machine-readable reason")
			after, err := json.Marshal(result)
			require.NoError(err)
			assert.Equal(string(before), string(after), "human rendering must not mutate the JSON result")
		})
	}
}

func inventoryArchiveState(t *testing.T, st *store.Store) map[string][]string {
	t.Helper()
	result := make(map[string][]string)
	for _, table := range []string{"sources", "source_settings", "messages", "message_bodies", "message_raw", "attachments", "sync_runs", "sync_run_items"} {
		rows, err := st.DB().QueryContext(t.Context(), "SELECT * FROM "+table)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		columns, err := rows.Columns()
		require.NoError(t, err)
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			require.NoError(t, rows.Scan(dest...))
			result[table] = append(result[table], fmt.Sprint(values))
		}
		require.NoError(t, rows.Err())
	}
	return result
}

// serial: production Gmail clients use the synthetic DefaultTransport.
func TestGmailInventoryProfileFailures(t *testing.T) {
	for _, tc := range []struct {
		mode, reason       string
		profiles, listings int
	}{
		{"before_error", "profile_failed", 1, 0},
		{"before_mismatch", "account_mismatch", 1, 0},
		{"after_error", "profile_failed", 2, 1},
		{"after_mismatch", "account_mismatch", 2, 1},
		{"unknown_history", "mailbox_changed_or_history_unknown", 2, 1},
		{"client_error", "provider_unavailable", 0, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
			require.NoError(err)
			gmailtest.Message(t, st, source.ID, "local")
			var profiles, listings int
			factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
				if !strings.HasSuffix(req.URL.Path, "/profile") {
					listings++
					return gmailtest.Page([]string{"remote"}, "")
				}
				profiles++
				if tc.mode == "before_error" || tc.mode == "after_error" && profiles == 2 {
					return "{", nil
				}
				if tc.mode == "before_mismatch" && profiles == 1 || tc.mode == "after_mismatch" && profiles == 2 {
					return strings.ReplaceAll(gmailtest.Profile("100"), "inventory@example.test", "different@example.test"), nil
				}
				if tc.mode == "unknown_history" {
					return gmailtest.Profile("0"), nil
				}
				return gmailtest.Profile("100"), nil
			})
			if tc.mode == "client_error" {
				factory = func(context.Context, *store.Source) (gmail.API, error) {
					return nil, errors.New("synthetic credential failure")
				}
			}
			result, err := Collect(t.Context(), st, factory, inventoryOptions(source.ID))
			require.Error(err)
			assert.Equal("inconclusive", result.Status)
			assert.Equal(tc.reason, result.Reason)
			assert.True(result.LocalComplete)
			assert.Nil(result.LocalNotObserved)
			assert.Equal(1, result.LocalUnassessed)
			assert.Equal(tc.profiles, profiles)
			assert.Equal(tc.listings, listings)
			assert.Equal(tc.listings, result.RemoteCount)
			assert.Equal(tc.listings > 0, result.RemoteComplete)
			if tc.listings == 0 {
				assert.Nil(result.RemoteOnly)
			} else {
				require.NotNil(result.RemoteOnly)
				assert.Equal([]string{"remote"}, result.RemoteOnly.IDs)
			}
		})
	}
}
