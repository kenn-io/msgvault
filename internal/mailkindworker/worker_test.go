package mailkindworker_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/mailkindworker"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const acceptedMailKind = `{"model":"jev-1.13.0","answers":{"transactional":{"type":"noul","noul":0.95},"kind":{"type":"choice","choice":"receipt","confidence":0.2,"probabilities":{"order":0,"shipment":0,"receipt":0.9,"invoice":0.1,"flight":0,"lodging":0,"reservation":0,"event_ticket":0,"subscription":0,"other":0}}}}`

func mailKindFixture(t *testing.T, grant bool) (*store.Store, mailkind.Config, int64, int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "mail-kind-1", "Purchase summary", "Your purchase has been paid.")
	require.NoError(t, err)
	cfg := mailkind.Config{Enabled: true, CredentialEnv: "MSGVAULT_TEST_MAIL_KIND_WORKER_KEY", RetentionDeclaration: "synthetic provider policy"}
	cfg.ApplyDefaults()
	t.Setenv(cfg.CredentialEnv, "synthetic-key")
	if grant {
		d, err := cfg.Disclosure()
		require.NoError(t, err)
		_, _, err = st.GrantMailKindConsentContext(t.Context(), d, "fixture", nil)
		require.NoError(t, err)
	}
	return st, cfg, source.ID, id
}

func fingerprint(t *testing.T, cfg mailkind.Config) string {
	t.Helper()
	d, err := cfg.Disclosure()
	require.NoError(t, err)
	fp, err := d.Fingerprint()
	require.NoError(t, err)
	return fp
}

func labelCount(t *testing.T, st *store.Store, id int64) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT count(*) FROM message_labels ml JOIN labels l ON l.id=ml.label_id WHERE ml.message_id=? AND l.source_id IS NULL AND l.label_type='auto' AND l.name='mv:kind/receipt'`), id).Scan(&n))
	return n
}

func TestMailKindWorkerPersistsOnlyLocalKind(t *testing.T) {
	st, cfg, _, id := mailKindFixture(t, true)
	require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Your purchase has been paid. https://shop.example/r?ref=abc'SecretPart //intranet/r?ticket=AbCdEfGhIj", Valid: true}, sql.NullString{}))
	input, _, err := st.MailKindInputContext(t.Context(), id)
	require.NoError(t, err)
	expectedPacket, eligible := mailkind.BuildPacket(input)
	require.True(t, eligible)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			State mailkind.Packet `json:"state"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, expectedPacket, request.State)
		_, _ = w.Write([]byte(acceptedMailKind))
	}))
	defer provider.Close()
	worker := mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}
	counts, err := worker.Run(t.Context(), 1, []int64{id})
	require.NoError(t, err)
	assert.Equal(t, mailkindworker.Counts{Classified: 1, Labeled: 1, Requests: 1}, counts)
	assert.Equal(t, 1, labelCount(t, st, id))
	counts, err = worker.Run(t.Context(), 1, []int64{id})
	require.NoError(t, err)
	assert.Zero(t, counts.Requests)
	_, token, err := st.MailKindInputContext(t.Context(), id)
	require.NoError(t, err)
	changed, err := st.ApplyMailKindLabelContext(t.Context(), fingerprint(t, cfg), id, token, "invoice", nil)
	require.NoError(t, err)
	assert.False(t, changed)
}

func TestMailKindWorkerPreflightSendsNothing(t *testing.T) {
	for _, mode := range []string{"no consent", "changed disclosure"} {
		t.Run(mode, func(t *testing.T) {
			st, cfg, _, id := mailKindFixture(t, mode != "no consent")
			if mode == "changed disclosure" {
				cfg.RetentionDeclaration += " changed"
			}
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = w.Write([]byte(acceptedMailKind))
			}))
			defer provider.Close()
			_, err := (mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, []int64{id})
			require.ErrorIs(t, err, mailkindworker.ErrConsentRequired)
			assert.Zero(t, requests.Load())
		})
	}
}

func TestMailKindWorkerMixedFormatsExcludeHTMLHistory(t *testing.T) {
	for _, tc := range []struct{ name, html, excerpt string }{
		{"authored and omitted", `<p>Current purchase note</p><blockquote>Private history</blockquote><div class="gmail_signature">Private signature</div>`, "Current purchase note"},
		{"all omitted", `<div class="gmail_quote">Private history</div><div class="gmail_signature">Private signature</div>`, ""},
		{"nested outlook reply", `<div><p>Current purchase note</p><div><div id="divRplyFwdMsg">From: Sender</div></div><p>Private history</p></div><p>Private signature</p>`, "Current purchase note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, cfg, _, id := mailKindFixture(t, true)
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id,
				sql.NullString{String: "Current purchase note Private history Private signature", Valid: true},
				sql.NullString{String: tc.html, Valid: true}))
			disclosure, err := cfg.Disclosure()
			require.NoError(t, err)
			assert.Contains(t, disclosure.DataFields, "authored text excerpt")
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var request struct {
					State mailkind.Packet `json:"state"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, tc.excerpt, request.State.Excerpt)
				assert.NotContains(t, request.State.Excerpt, "Private")
				if requests.Load() == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = w.Write([]byte(acceptedMailKind))
			}))
			defer provider.Close()
			counts, err := (mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, nil)
			require.NoError(t, err)
			assert.Equal(t, mailkindworker.Counts{Classified: 1, Labeled: 1, Requests: 2}, counts)
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}

func TestMailKindWorkerAutomaticRetryKeepsFailedItemAndTail(t *testing.T) {
	for _, failure := range []string{"HTTP 400", "malformed", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			st, cfg, _, first := mailKindFixture(t, true)
			_, second, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "second", "Purchase B", "Second paid notice")
			require.NoError(t, err)
			_, third, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "third", "Purchase C", "Third paid notice")
			require.NoError(t, err)
			_, fourth, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "fourth", "Purchase D", "Fourth paid notice")
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			seen := []string{}
			fail := true
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					State mailkind.Packet `json:"state"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				seen = append(seen, request.State.Subject)
				if fail && request.State.Subject == "Purchase B" {
					switch failure {
					case "HTTP 400":
						w.WriteHeader(http.StatusBadRequest)
					case "malformed":
						_, _ = w.Write([]byte(`{"model":`))
					case "cancel":
						cancel()
						<-r.Context().Done()
					}
					return
				}
				_, _ = w.Write([]byte(acceptedMailKind))
			}))
			defer provider.Close()
			worker := mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}
			counts, err := worker.Run(ctx, 3, nil)
			require.Error(t, err)
			assert.Equal(t, 1, counts.Labeled)
			assert.Equal(t, []string{"Purchase summary", "Purchase B"}, seen)
			assert.Equal(t, 1, labelCount(t, st, first))
			assert.Zero(t, labelCount(t, st, second))
			assert.Zero(t, labelCount(t, st, third))
			assert.Zero(t, labelCount(t, st, fourth))
			fail = false
			seen = nil
			counts, err = worker.Run(t.Context(), 2, nil)
			require.NoError(t, err)
			assert.Equal(t, 2, counts.Labeled)
			assert.Equal(t, []string{"Purchase B", "Purchase C"}, seen)
			assert.Zero(t, labelCount(t, st, fourth), "retry remains bounded")
			seen = nil
			counts, err = worker.Run(t.Context(), 1, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, counts.Labeled)
			assert.Equal(t, []string{"Purchase D"}, seen)
			counts, err = worker.Run(t.Context(), 3, nil)
			require.NoError(t, err)
			assert.Zero(t, counts.Requests)
		})
	}
}

func TestMailKindWorkerDurableUndecidedAndExplicitProgress(t *testing.T) {
	st, cfg, sourceID, first := mailKindFixture(t, true)
	_, second, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "second", "Notice B", "Second notice")
	require.NoError(t, err)
	_, outside, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "outside@example.test", "outside", "Notice C", "Outside scope")
	require.NoError(t, err)
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{sourceID})
	requests := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte(strings.Replace(acceptedMailKind, `"noul":0.95`, `"noul":0.5`, 1)))
	}))
	defer provider.Close()
	worker := mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}
	counts, err := worker.Run(ctx, 5, []int64{second, second, outside, outside, outside + 10000})
	require.NoError(t, err)
	assert.Equal(t, 3, counts.Undecided)
	ids, err := st.NextMailKindCandidatesContext(ctx, fingerprint(t, cfg), 2)
	require.NoError(t, err)
	assert.Equal(t, []int64{first, second}, ids)
	counts, err = worker.Run(ctx, 1, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, counts.Undecided)
	counts, err = worker.Run(ctx, 1, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, counts.Undecided)
	counts, err = worker.Run(ctx, 1, nil)
	require.NoError(t, err)
	assert.Zero(t, counts.Requests)
	assert.Equal(t, 3, requests)
}

func TestMailKindWorkerKeepsSentMailAndDraftsLocal(t *testing.T) {
	for _, tc := range []struct {
		name, role    string
		movedFromSent bool
	}{
		{"incoming", "", false},
		{"sent from an unrecognized alias", store.LabelSystemRoleSent, false},
		{"draft without a sender", store.LabelSystemRoleDrafts, false},
		{"moved out of Sent from an unrecognized alias", "", true},
	} {
		outbound := tc.role != "" || tc.movedFromSent
		for _, run := range []string{"automatic", "explicit"} {
			t.Run(tc.name+" "+run, func(t *testing.T) {
				st, cfg, sourceID, id := mailKindFixture(t, true)
				if tc.role != "" {
					labels, err := st.EnsureLabelsBatch(t.Context(), sourceID, map[string]store.LabelInfo{
						"folder": {Name: "Folder", Type: "system", SystemRole: tc.role},
					})
					require.NoError(t, err)
					require.NoError(t, st.AddMessageLabels(t.Context(), id, []int64{labels["folder"]}))
				}
				if tc.movedFromSent {
					// IMAP keeps the Sent origin after the message is moved to another folder.
					_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET metadata = '{"imap_content_origin":"sent"}' WHERE id = ?`), id)
					require.NoError(t, err)
				}
				_, _, err := st.MailKindInputContext(t.Context(), id)
				if outbound {
					require.ErrorIs(t, err, store.ErrMailKindIneligible)
				} else {
					require.NoError(t, err)
				}
				var requests atomic.Int32
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					requests.Add(1)
					_, _ = w.Write([]byte(acceptedMailKind))
				}))
				defer provider.Close()
				var ids []int64
				if run == "explicit" {
					ids = []int64{id}
				}
				_, err = (mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, ids)
				require.NoError(t, err)
				if outbound {
					assert.Zero(t, requests.Load())
					assert.Zero(t, labelCount(t, st, id))
				} else {
					assert.EqualValues(t, 1, requests.Load())
					assert.Equal(t, 1, labelCount(t, st, id))
				}
			})
		}
	}
}

func TestMailKindWorkerSkipsExcludedOrUnavailableEvidence(t *testing.T) {
	for _, mode := range []string{"credentials", "raw only", "empty body"} {
		t.Run(mode, func(t *testing.T) {
			st, cfg, _, id := mailKindFixture(t, true)
			text, html := "", ""
			switch mode {
			case "credentials":
				text = "Your sign-in code is 654321."
			case "raw only":
				require.NoError(t, st.UpsertMessageRaw(id, []byte("From: sender@example.test\r\nSubject: Purchase summary\r\n\r\nYour purchase has been paid.")))
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_bodies WHERE message_id=?`), id)
				require.NoError(t, err)
			}
			if mode != "raw only" {
				require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: text, Valid: true}, sql.NullString{String: html, Valid: true}))
			}
			requests := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests++; _, _ = w.Write([]byte(acceptedMailKind)) }))
			defer provider.Close()
			counts, err := (mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, nil)
			require.NoError(t, err)
			if mode == "empty body" {
				assert.Equal(t, 1, requests)
				assert.Equal(t, 1, counts.Labeled)
			} else {
				assert.Zero(t, requests)
				assert.Equal(t, 1, counts.Undecided)
			}
		})
	}
}

func TestMailKindWorkerRejectsChangedEvidenceBeforeCompletion(t *testing.T) {
	for _, belowThreshold := range []bool{false, true} {
		t.Run(strconv.FormatBool(belowThreshold), func(t *testing.T) {
			st, cfg, _, first := mailKindFixture(t, true)
			_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "changed", "Purchase B", "Old body")
			require.NoError(t, err)
			change := true
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					State mailkind.Packet `json:"state"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					return
				}
				response := acceptedMailKind
				if change && request.State.Subject == "Purchase B" {
					assert.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Changed body", Valid: true}, sql.NullString{}))
					if belowThreshold {
						response = strings.Replace(response, `"noul":0.95`, `"noul":0.5`, 1)
					}
				}
				_, _ = w.Write([]byte(response))
			}))
			defer provider.Close()
			worker := mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}
			counts, err := worker.Run(t.Context(), 2, nil)
			require.ErrorIs(t, err, store.ErrMailKindStale)
			assert.Equal(t, 1, counts.Labeled)
			assert.Equal(t, 1, labelCount(t, st, first))
			assert.Zero(t, labelCount(t, st, id))
			ids, err := st.NextMailKindCandidatesContext(t.Context(), fingerprint(t, cfg), 1)
			require.NoError(t, err)
			assert.Equal(t, []int64{id}, ids)
			change = false
			counts, err = worker.Run(t.Context(), 1, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, counts.Labeled)
		})
	}
}

type revokeAfterRequest struct {
	mailkindworker.Store

	st          *store.Store
	fingerprint string
}

func (s revokeAfterRequest) MailKindConsentEgressContext(ctx context.Context, fp string, dispatch func() error) (bool, error) {
	allowed, err := s.Store.MailKindConsentEgressContext(ctx, fp, dispatch)
	if err == nil && allowed {
		_, err = s.st.RevokeMailKindConsentContext(ctx, s.fingerprint, "fixture", nil)
	}
	return allowed, err
}
func TestMailKindWorkerRevocationBlocksLabelAndRetry(t *testing.T) {
	st, cfg, _, id := mailKindFixture(t, true)
	fp := fingerprint(t, cfg)
	for _, retry := range []bool{false, true} {
		d, err := cfg.Disclosure()
		require.NoError(t, err)
		_, _, err = st.GrantMailKindConsentContext(t.Context(), d, "fixture", nil)
		require.NoError(t, err)
		requests := 0
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests++
			if retry {
				w.WriteHeader(http.StatusTooManyRequests)
			} else {
				_, _ = w.Write([]byte(acceptedMailKind))
			}
		}))
		counts, err := (mailkindworker.Worker{Store: revokeAfterRequest{st, st, fp}, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, nil)
		provider.Close()
		require.ErrorIs(t, err, mailkindworker.ErrConsentRequired)
		assert.Equal(t, 1, requests)
		assert.Zero(t, counts.Labeled)
		assert.Zero(t, labelCount(t, st, id))
	}
}

func TestMailKindWorkerWriteAdmissionFailureLeavesProgress(t *testing.T) {
	st, cfg, _, id := mailKindFixture(t, true)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(acceptedMailKind)) }))
	defer provider.Close()
	worker := mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL, BeginMutation: func(context.Context) (func(), error) { return nil, errors.New("fixture busy") }}
	_, err := worker.Run(t.Context(), 1, nil)
	require.ErrorContains(t, err, "fixture busy")
	ids, err := st.NextMailKindCandidatesContext(t.Context(), fingerprint(t, cfg), 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{id}, ids)
}

// Hydrate through the real Store after its skip snapshot but before acknowledgment.
type hydrateAfterInput struct {
	mailkindworker.Store

	st *store.Store
	id int64
}

func (s hydrateAfterInput) MailKindInputContext(ctx context.Context, id int64) (mailkind.Input, string, error) {
	in, token, err := s.Store.MailKindInputContext(ctx, id)
	if id == s.id && errors.Is(err, store.ErrMailKindIneligible) {
		if writeErr := s.st.UpsertMessageBodyContext(ctx, id, sql.NullString{String: "Hydrated paid notice", Valid: true}, sql.NullString{}); writeErr != nil {
			return in, token, writeErr
		}
	}
	return in, token, err
}

func TestMailKindWorkerRejectsHydrationBeforeSkipCompletion(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		t.Run(strconv.FormatBool(oversized), func(t *testing.T) {
			st, cfg, _, first := mailKindFixture(t, true)
			_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture-owner@example.test", "hydrate", "Purchase B", "Body")
			require.NoError(t, err)
			if oversized {
				require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: strings.Repeat("界", (1<<20)/3+1), Valid: true}, sql.NullString{}))
			} else {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_bodies WHERE message_id=?`), id)
				require.NoError(t, err)
			}
			input, _, err := st.MailKindInputContext(t.Context(), id)
			require.ErrorIs(t, err, store.ErrMailKindIneligible)
			assert.Empty(t, input.BodyText, "oversized multibyte bodies are bounded in the database read")
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(acceptedMailKind)) }))
			defer provider.Close()
			worker := mailkindworker.Worker{Store: hydrateAfterInput{st, st, id}, Config: cfg, Endpoint: provider.URL}
			counts, err := worker.Run(t.Context(), 2, nil)
			require.ErrorIs(t, err, store.ErrMailKindStale)
			assert.Equal(t, 1, counts.Labeled)
			assert.Equal(t, 1, counts.Requests)
			assert.Equal(t, 1, labelCount(t, st, first))
			ids, err := st.NextMailKindCandidatesContext(t.Context(), fingerprint(t, cfg), 1)
			require.NoError(t, err)
			assert.Equal(t, []int64{id}, ids)
			counts, err = worker.Run(t.Context(), 1, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, counts.Labeled)
		})
	}
}

// A credential in any locally checked field keeps the message away from the
// provider; fields that are sent show their masking or trimming.
func TestMailKindWorkerChecksEveryEvidenceField(t *testing.T) {
	const credential = "Your verification code is 482913"
	exec := func(t *testing.T, st *store.Store, query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
		require.NoError(t, err)
	}
	recipient := func(kind string) func(*testing.T, *store.Store, int64, int64) {
		return func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			participant, err := st.EnsureParticipant("person@example.test", "Person", "example.test")
			require.NoError(t, err)
			exec(t, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address) VALUES (?, ?, ?, ?, 'person@example.test')`,
				id, participant, kind, credential)
		}
	}
	for _, tc := range []struct {
		name             string
		setup            func(t *testing.T, st *store.Store, sourceID, id int64)
		subject, excerpt string // set when the message must reach the provider
	}{
		{"snippet", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE messages SET snippet = ? WHERE id = ?`, credential, id)
		}, "", ""},
		{"conversation title", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE conversations SET title = ? WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`, credential, id)
		}, "", ""},
		{"attachment name", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `INSERT INTO attachments (message_id, filename, mime_type, storage_path) VALUES (?, ?, 'image/png', 'fixture')`, id, credential+".png")
		}, "", ""},
		{"sender name", recipient("from"), "", ""},
		{"recipient name", recipient("to"), "", ""},
		{"credential past repeated recipient rows", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			// More rows than a list query reads, all with the same value, so
			// the screened values look short while the credential is cut off.
			st.SetMailKindListRowsForTest(2)
			for _, key := range []string{"first", "second", "third"} {
				participant, err := st.EnsureParticipantByIdentifier("synthetic", key, "Person")
				require.NoError(t, err)
				exec(t, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES (?, ?, 'to', 'Person')`, id, participant)
			}
			participant, err := st.EnsureParticipantByIdentifier("synthetic", "last", credential)
			require.NoError(t, err)
			exec(t, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES (?, ?, 'to', ?)`, id, participant, credential)
		}, "", ""},
		{"second sender name", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			first, err := st.EnsureParticipant("shop@example.test", "Shop", "example.test")
			require.NoError(t, err)
			exec(t, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address) VALUES (?, ?, 'from', 'Shop', 'shop@example.test')`, id, first)
			recipient("from")(t, st, 0, id)
		}, "", ""},
		{"label", func(t *testing.T, st *store.Store, sourceID, id int64) {
			t.Helper()
			labels, err := st.EnsureLabelsBatch(t.Context(), sourceID, map[string]store.LabelInfo{"private": {Name: credential, Type: "user"}})
			require.NoError(t, err)
			require.NoError(t, st.AddMessageLabels(t.Context(), id, []int64{labels["private"]}))
		}, "", ""},
		{"harmless attachment name", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `INSERT INTO attachments (message_id, filename, mime_type, storage_path) VALUES (?, 'receipt.png', 'image/png', 'fixture')`, id)
		}, "Purchase summary", "Your purchase has been paid."},
		{"subject masking", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE messages SET subject = 'Order 48291377 for alice@example.test' WHERE id = ?`, id)
		}, "Order [digits] for [local]@example.test", "Your purchase has been paid."},
		{"credential split across HTML blocks", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{},
				sql.NullString{String: `<div>Your verification</div><div>code is AB12CD</div>`, Valid: true}))
		}, "", ""},
		{"harmless split across HTML blocks", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{},
				sql.NullString{String: `<div>Your order</div><div>ships today</div>`, Valid: true}))
		}, "Purchase summary", "Your order ships today"},
		{"control characters inside an address and digits", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE messages SET subject = ? WHERE id = ?`, "Order 12\x0134 for alice@\x01example.test", id)
		}, "Order [digits] for [local]@example.test", "Your purchase has been paid."},
		{"secret cue without a code", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE messages SET subject = 'Keep your backup codes safe' WHERE id = ?`, id)
		}, "", ""},
		{"spaced letters code", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Your code is Q X R T W M", Valid: true}, sql.NullString{}))
		}, "", ""},
		{"cue in subject, code in body", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			exec(t, st, `UPDATE messages SET subject = 'Your code' WHERE id = ?`, id)
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "qxrtwm", Valid: true}, sql.NullString{}))
		}, "", ""},
		{"long hyphenated code", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Your code: qxrt-wmpl-zkab", Valid: true}, sql.NullString{}))
		}, "", ""},
		{"mixed-case letters code", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Your code is qxrTwm", Valid: true}, sql.NullString{}))
		}, "", ""},
		{"split digits after a cue", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Your sign-in code: 4·8·2·9·1·3", Valid: true}, sql.NullString{}))
		}, "", ""},
		{"split digits are masked", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Call 555 123 4567 about delivery.", Valid: true}, sql.NullString{}))
		}, "Purchase summary", "Call [digits] about delivery."},
		{"link wrapped over three lines", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{String: "Track https://shop.example/r?t=AbCd\nEfGhIjKl\nMnOpQrSt today.", Valid: true}, sql.NullString{}))
		}, "Purchase summary", "Track [url] today."},
		{"body trimming", func(t *testing.T, st *store.Store, _, id int64) {
			t.Helper()
			require.NoError(t, st.UpsertMessageBodyContext(t.Context(), id, sql.NullString{}, sql.NullString{String: `<div>Paid, thanks.</div><div>-- <br>Alice Example</div>` +
				`<div><b>From:</b> Sam<br><b>Sent:</b> Monday, December 1, 2026 10:00 AM<br><b>Subject:</b> Invoice</div><div>Private quoted history</div>`, Valid: true}))
		}, "Purchase summary", "Paid, thanks."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, cfg, sourceID, id := mailKindFixture(t, true)
			tc.setup(t, st, sourceID, id)
			var packets []mailkind.Packet
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					State mailkind.Packet `json:"state"`
				}
				assert.NoError(t, json.UnmarshalRead(r.Body, &request))
				packets = append(packets, request.State)
				_, _ = w.Write([]byte(acceptedMailKind))
			}))
			defer provider.Close()
			_, err := (mailkindworker.Worker{Store: st, Config: cfg, Endpoint: provider.URL}).Run(t.Context(), 1, []int64{id})
			require.NoError(t, err)
			if tc.subject == "" {
				assert.Empty(t, packets)
				return
			}
			require.Len(t, packets, 1)
			assert.Equal(t, tc.subject, packets[0].Subject)
			assert.Equal(t, tc.excerpt, packets[0].Excerpt)
		})
	}
}
