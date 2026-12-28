package parcelsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestSyncResumesFetchedDeliveriesAfterYield covers the pass after a yield,
// including one where a scheduler tick queued during the yield merged into it,
// so the scheduler doesn't mark it a continuation.
func TestSyncResumesFetchedDeliveriesAfterYield(t *testing.T) {
	for _, tc := range []struct {
		name         string
		continuation bool
	}{
		{"continuation", true},
		{"tick merged into the follow-up", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			ctx, yield := jobctx.WithPreemption(t.Context())
			requests := 0
			syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
				requests++
				if requests == 1 {
					yield()
					_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[]}`)
			})
			first, err := syncer.Sync(ctx)
			require.NoError(t, err)
			next := t.Context()
			if tc.continuation {
				next = jobctx.WithContinuation(next)
			}
			_, err = syncer.Sync(next)
			require.NoError(t, err)
			stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{"fedex:ABC123"})
			require.NoError(t, err)
			assert.NotZero(t, stored["fedex:ABC123"].ID, "a delivery must survive a yield even if Parcel no longer returns it")
		})
	}
}

// yieldAfterChecks raises its context's yield on the limit-th check for one.
type yieldAfterChecks struct {
	context.Context

	checks, limit atomic.Int32
	yield         func()
}

func (c *yieldAfterChecks) Value(key any) any {
	if fmt.Sprintf("%T", key) == "jobctx.preemptionKey" && c.checks.Add(1) == c.limit.Load() {
		c.yield()
	}
	return c.Context.Value(key)
}

// TestSyncFinishesMatchingMailAcrossYields yields every pass long before the
// search for a delivery's mail could finish, so it completes only if each pass
// resumes where the last stopped.
func TestSyncFinishesMatchingMailAcrossYields(t *testing.T) {
	const mails = 12
	for _, tc := range []struct {
		name     string
		archived bool
	}{
		{"delivery Parcel returns", false},
		{"archived delivery Parcel dropped", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			deliveries := `{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"first","date":"2026-12-01"}]}`
			syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[%s]}`, deliveries)
			})
			var seeded Summary
			if tc.archived {
				var err error
				seeded, err = syncer.Sync(t.Context())
				require.NoError(t, err)
				deliveries = ""
			}
			var want []int64
			for i := range mails {
				want = append(want, addMail(t, f, fmt.Sprintf("mail-%d", i), "Tracking ABC123", fmt.Sprintf("<mail-%d@example.test>", i)))
			}
			passes := 0
			for ; passes < 3*mails; passes++ {
				base, yield := jobctx.WithPreemption(t.Context())
				base = jobctx.WithProgress(base)
				if passes > 0 {
					base = jobctx.WithContinuation(base)
				}
				ctx := &yieldAfterChecks{Context: base, yield: yield}
				ctx.limit.Store(8)
				summary, err := syncer.Sync(ctx)
				require.NoError(t, err)
				if seeded.SourceID == 0 {
					seeded = summary
				}
				if !jobctx.PreemptionRequested(ctx) {
					break
				}
				require.True(t, jobctx.HasProgress(ctx), "pass %d yielded without saving progress", passes)
			}
			require.Less(t, passes, 3*mails, "sync never finished")
			require.Greater(t, passes, 1, "no pass yielded mid-match")
			key := "fedex:ABC123"
			ids := []string{key, scanID(key, event{Description: "first", Date: "2026-12-01"})}
			stored, err := f.Store.StoredMessagesContext(t.Context(), seeded.SourceID, "message_json", ids)
			require.NoError(t, err)
			for _, id := range ids {
				require.NotZero(t, stored[id].ID)
				msg, err := f.Store.GetMessageContext(t.Context(), stored[id].ID)
				require.NoError(t, err)
				assert.ElementsMatch(t, want, msg.LinkedMessageIDs, id)
			}
			for _, id := range want {
				mail, err := f.Store.GetMessageContext(t.Context(), id)
				require.NoError(t, err)
				assert.Contains(t, mail.LinkedMessageIDs, stored[key].ID)
			}
		})
	}
}

// TestSyncCancelledDuringMailReadChecksThatMailAgain cancels a pass at each of
// its early stop checks, one per run, so some cancellation lands while a mail is
// being read. The resumed pass must still link every mail.
func TestSyncCancelledDuringMailReadChecksThatMailAgain(t *testing.T) {
	const mails = 4
	for limit := int32(1); limit <= 3*mails; limit++ {
		t.Run(fmt.Sprintf("cancelled at check %d", limit), func(t *testing.T) {
			f := storetest.New(t)
			syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2}]}`)
			})
			var want []int64
			for i := range mails {
				want = append(want, addMail(t, f, fmt.Sprintf("mail-%d", i), "Tracking ABC123", fmt.Sprintf("<mail-%d@example.test>", i)))
			}
			base, cancel := context.WithCancel(jobctx.WithProgress(t.Context()))
			defer cancel()
			ctx := &yieldAfterChecks{Context: base, yield: cancel}
			ctx.limit.Store(limit)
			cancelled, _ := syncer.Sync(ctx)
			summary := cancelled
			if cancelled.SourceID == 0 {
				var err error
				summary, err = syncer.Sync(t.Context())
				require.NoError(t, err)
			}
			_, err := syncer.Sync(t.Context())
			require.NoError(t, err)
			stored, err := f.Store.StoredMessagesContext(t.Context(), summary.SourceID, "message_json", []string{"fedex:ABC123"})
			require.NoError(t, err)
			require.NotZero(t, stored["fedex:ABC123"].ID)
			msg, err := f.Store.GetMessageContext(t.Context(), stored["fedex:ABC123"].ID)
			require.NoError(t, err)
			assert.ElementsMatch(t, want, msg.LinkedMessageIDs)
		})
	}
}

func newSyncer(t *testing.T, f *storetest.Fixture, handler http.HandlerFunc) *Syncer {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	return NewSyncer(f.Store, client, "parcel@example.test")
}

func addMail(t *testing.T, f *storetest.Fixture, sourceID, subject, messageID string) int64 {
	t.Helper()
	id := f.NewMessage().WithSourceMessageID(sourceID).WithSubject(subject).Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), messageID, id)
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertFTS(id, subject, "", "", "", ""))
	return id
}

func TestSyncDates(t *testing.T) {
	f := storetest.New(t)
	date := "unreadable"
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[{"event":"first","date":"November 2, 2026 09:00"},{"event":"second","date":"%s"}]}]}`, date)
	})
	var err error
	syncer.loc, err = time.LoadLocation("America/Toronto")
	require.NoError(t, err)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, first.Failed)
	key := "fedex:385900000000"
	badID := scanID(key, event{Description: "second", Date: date})
	found, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key, badID})
	require.NoError(t, err)
	require.NotZero(t, found[key].ID)
	require.NotZero(t, found[badID].ID)
	assert.Equal(t, time.Date(2026, 11, 2, 14, 0, 0, 0, time.UTC), found[key].SentAt.Time.UTC())
	assert.False(t, found[badID].SentAt.Valid)
	assert.Contains(t, string(found[badID].Raw), `"date":"unreadable"`)
	date = "2026-11-06 17:30:12"
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Added)
	scan := scanID(key, event{Description: "second", Date: date})
	found, err = f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{scan})
	require.NoError(t, err)
	require.NotZero(t, found[scan].ID)
	assert.Equal(t, time.Date(2026, 11, 6, 22, 30, 12, 0, time.UTC), found[scan].SentAt.Time.UTC())
}

func TestParcelExpected(t *testing.T) {
	loc := time.FixedZone("UTC+9", 9*60*60)
	status := 2
	item := delivery{StatusCode: &status, DateExpected: "2026-11-05", DateExpectedEnd: "2026-11-06"}
	fields := deliveryMessage("parcel", item, time.Time{}, loc).Records[0].Fields
	assert.Equal(t, "2026-11-05", fields["expected_arrival_after"])
	assert.Equal(t, "2026-11-06", fields["expected_arrival_before"])
	assert.Equal(t, "2026-11-06", parcelExpected(0, "November 6, 2026", loc))
	assert.Equal(t, "2026-11-05T15:00:00Z", parcelExpected(0, "2026-11-06 00:00", loc))
	assert.Equal(t, "1970-01-01T00:00:01Z", parcelExpected(1, "2026-11-06", loc))
}

func TestSyncRefreshesDispatchLinks(t *testing.T) {
	f := storetest.New(t)
	firstMail := addMail(t, f, "mail-0", "Tracking 385900000000", "<mail-0@example.test>")
	events := `{"event":"first","date":"2026-12-01"}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[%s]}]}`, events)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	lateMail := addMail(t, f, "mail-1", "Tracking 385900000000", "<mail-1@example.test>")
	events += `,{"event":"second","date":"2026-12-02"}`
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Added)
	key := "fedex:385900000000"
	ids := []string{key, scanID(key, event{Description: "first", Date: "2026-12-01"}), scanID(key, event{Description: "second", Date: "2026-12-02"})}
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", ids)
	require.NoError(t, err)
	for _, id := range ids {
		require.NotZero(t, stored[id].ID)
		msg, err := f.Store.GetMessageContext(t.Context(), stored[id].ID)
		require.NoError(t, err)
		assert.ElementsMatch(t, []int64{firstMail, lateMail}, msg.LinkedMessageIDs)
		mail, err := f.Store.GetMessageContext(t.Context(), firstMail)
		require.NoError(t, err)
		assert.Contains(t, mail.LinkedMessageIDs, stored[id].ID)
	}
}

func TestSyncIsIdempotent(t *testing.T) {
	f := storetest.New(t)
	date := "unreadable"
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[{"event":"first","date":"2026-12-01"},{"event":"second","date":"%s"}]}]}`, date)
	})
	_, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	repeated, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, repeated.Updated)
	date = "2026-12-02"
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	third, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, third.Added)
	assert.Zero(t, third.Updated)
}

func TestSyncSucceedsForUnrecognizedScanDate(t *testing.T) {
	f := storetest.New(t)
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"scan","date":"unreadable"}]}]}`)
	})
	for range 2 {
		summary, err := syncer.Sync(t.Context())
		require.NoError(t, err)
		assert.Zero(t, summary.Failed)
		scan := scanID("fedex:ABC123", event{Description: "scan", Date: "unreadable"})
		stored, err := f.Store.StoredMessagesContext(t.Context(), summary.SourceID, "message_json", []string{scan})
		require.NoError(t, err)
		require.NotZero(t, stored[scan].ID)
		assert.Contains(t, string(stored[scan].Raw), `"date":"unreadable"`)
	}
}

func TestShipmentReferences(t *testing.T) {
	for _, tc := range []struct {
		name, tracking, subject, body string
		deleted, want                 bool
	}{
		{"subject", "ABC123", "Tracking ABC123", "", false, true},
		{"body", "ABC123", "Your order shipped", "Tracking ABC123", false, true},
		{"digit prefix", "385900000000", "Tracking 3859000000001", "", false, false},
		{"letter prefix", "ABC", "Tracking ABCD", "", false, false},
		{"spaced tracking", "1234 5678 9012", "Tracking 123456789012", "", false, true},
		{"provider deleted", "ABC123", "Tracking ABC123", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			id := addMail(t, f, "mail", tc.subject, "<mail@example.test>")
			if tc.body != "" {
				require.NoError(t, f.Store.UpsertMessageBody(id, sql.NullString{String: tc.body, Valid: true}, sql.NullString{}))
				require.NoError(t, f.Store.UpsertFTS(id, tc.subject, tc.body, "", "", ""))
			}
			if tc.deleted {
				require.NoError(t, f.Store.MarkMessageDeleted(f.Source.ID, "mail"))
			}
			refs, err := shipmentReferences(t.Context(), f.Store, delivery{TrackingNumber: tc.tracking}, messageimport.ImportedMessage{}, nil)
			require.NoError(t, err)
			if tc.want {
				assert.Equal(t, []messageimport.MessageReference{{RFCMessageID: "mail@example.test"}}, refs)
			} else {
				assert.Empty(t, refs)
			}
		})
	}
}

func TestShipmentReferencesSkipsUnusableMessageID(t *testing.T) {
	f := storetest.New(t)
	addMail(t, f, "long", "Tracking ABC123", "<"+strings.Repeat("x", 600)+"@example.test>")
	addMail(t, f, "control", "Tracking ABC123", "<bad\x01id@example.test>")
	addMail(t, f, "mail", "Tracking ABC123", "<mail@example.test>")

	refs, err := shipmentReferences(t.Context(), f.Store, delivery{TrackingNumber: "ABC123"}, messageimport.ImportedMessage{}, nil)

	require.NoError(t, err)
	assert.Equal(t, []messageimport.MessageReference{{RFCMessageID: "mail@example.test"}}, refs)
}

func TestSyncUpgradesVersionOneScan(t *testing.T) {
	f := storetest.New(t)
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC","status_code":2,"events":[{"event":"dispatch","date":"2026-11-02 09:00:00"},{"event":"scan","date":"2026-11-06 17:30:12"}]}]}`)
	})
	syncer.loc = time.UTC
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := scanID("fedex:ABC", event{Description: "scan", Date: "2026-11-06 17:30:12"})
	rows, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	var old messageimport.ImportedMessage
	require.NoError(t, json.Unmarshal(rows[key].Raw, &old))
	old.Metadata["writer_version"] = 1
	old.SentAt = "2026-11-02T09:00:00Z"
	raw, err := json.Marshal(old)
	require.NoError(t, err)
	id := rows[key].ID
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at = ? WHERE id = ?`), time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC), id)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), raw, id)
	require.NoError(t, err)
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	rows, err = f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, id, rows[key].ID)
	assert.True(t, rows[key].SentAt.Valid)
	assert.Equal(t, time.Date(2026, 11, 6, 17, 30, 12, 0, time.UTC), rows[key].SentAt.Time.UTC())
	assert.Contains(t, string(rows[key].Raw), `"writer_version":2`)
	assert.Contains(t, string(rows[key].Raw), `"sent_at":"2026-11-06T17:30:12Z"`)
}

func TestReadStoredRefusesUnknownData(t *testing.T) {
	for _, tc := range []struct {
		name, kind, raw string
	}{
		{"missing raw", statusMessageType, ""},
		{"invalid JSON", statusMessageType, "not json"},
		{"unknown member", statusMessageType, `{"future_field":true}`},
		{"unknown delivery metadata", statusMessageType, `{"metadata":{"future_key":true}}`},
		{"unknown scan metadata", eventMessageType, `{"metadata":{"future_key":true}}`},
		{"new delivery writer", statusMessageType, fmt.Sprintf(`{"metadata":{"writer_version":%d}}`, storedVersion+1)},
		{"new scan writer", eventMessageType, fmt.Sprintf(`{"metadata":{"writer_version":%d}}`, storedVersion+1)},
		{"unknown record field", statusMessageType, `{"records":[{"type":"ParcelDelivery","fields":{"future_field":"x"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readStored(store.StoredMessage{ID: 1, Raw: []byte(tc.raw)}, tc.kind)
			require.ErrorIs(t, err, errUnreadableStored)
		})
	}
}

func TestSyncUpdatesDeliveryStatus(t *testing.T) {
	f := storetest.New(t)
	status := 2
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC1234","status_code":%d}]}`, status)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:ABC1234"
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	require.NotZero(t, stored[key].ID)
	status = 0
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	updated, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, stored[key].ID, updated[key].ID)
	assert.Contains(t, string(updated[key].Raw), "delivered")
}

func TestClientRefusalAndRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "recent", r.URL.Query().Get("filter_mode"))
		assert.Equal(t, "key", r.Header.Get("Api-Key"))
		_, _ = fmt.Fprint(w, `{"success":false,"error_message":"rate limit"}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	_, err = client.recent(t.Context())
	require.ErrorContains(t, err, "rate limit")
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, server.URL, http.StatusFound) }))
	defer redirect.Close()
	client.base = redirect.URL
	_, err = client.recent(t.Context())
	require.ErrorContains(t, err, "HTTP 302")
}

func TestSyncKeepsDeliveryWhenRawIsMissing(t *testing.T) {
	f := storetest.New(t)
	scan := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[%s]}]}`, scan)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	syncer := NewSyncer(f.Store, client, "parcel@example.test")
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:385900000000"
	prior, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	id := prior[key].ID
	require.NotZero(t, id)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), id)
	require.NoError(t, err)
	scan = `{"event":"scan","date":"December 3, 2026 04:40"}`
	next, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unreadable raw data")
	assert.Equal(t, 1, next.Failed)
	assert.Zero(t, next.Added)
	after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, id, after[key].ID)
	assert.Nil(t, after[key].Raw)
	missingScan := scanID(key, event{Description: "scan", Date: "December 3, 2026 04:40"})
	notWritten, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{missingScan})
	require.NoError(t, err)
	assert.Zero(t, notWritten[missingScan].ID)
}

func TestClientUsesHTTP1WhenServerOffersHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 1, r.ProtoMajor)
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[]}`)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	transport, ok := client.http.Transport.(*http.Transport)
	require.True(t, ok)
	serverTransport, ok := server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	transport.TLSClientConfig.RootCAs = serverTransport.TLSClientConfig.RootCAs
	_, err = client.recent(t.Context())
	require.NoError(t, err)
}

func TestSyncDoesNotOverwriteUnreadableScan(t *testing.T) {
	f := storetest.New(t)
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC","status_code":2,"events":[{"event":"first","date":"2026-12-01"},{"event":"second","date":"2026-12-02"}]}]}`)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	a := scanID("fedex:ABC", event{Description: "first", Date: "2026-12-01"})
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{a})
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(stored[a].Raw, &raw))
	metadata, ok := raw["metadata"].(map[string]any)
	require.True(t, ok)
	metadata["future_key"] = "preserve"
	future, err := json.Marshal(raw)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), future, stored[a].ID)
	require.NoError(t, err)
	summary, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unreadable raw data")
	require.ErrorContains(t, err, a)
	assert.Equal(t, 1, summary.Failed)
	assert.Equal(t, 2, summary.Skipped)
	after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{a})
	require.NoError(t, err)
	assert.Equal(t, future, after[a].Raw)
}

func TestSyncLinksOmittedScan(t *testing.T) {
	f := storetest.New(t)
	events := `{"event":"first","date":"2026-12-01"}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[%s]}]}`, events)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:ABC123"
	scan := scanID(key, event{Description: "first", Date: "2026-12-01"})
	ids := []string{key, scan}
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", ids)
	require.NoError(t, err)
	mail := addMail(t, f, "late-mail", "Tracking ABC123", "<late@example.test>")
	events = ""
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	for _, id := range ids {
		msg, err := f.Store.GetMessageContext(t.Context(), stored[id].ID)
		require.NoError(t, err)
		assert.Contains(t, msg.LinkedMessageIDs, mail)
	}
	msg, err := f.Store.GetMessageContext(t.Context(), mail)
	require.NoError(t, err)
	assert.Contains(t, msg.LinkedMessageIDs, stored[scan].ID)
}

func TestSyncLinksMailAfterDeliveryLeavesRecent(t *testing.T) {
	f := storetest.New(t)
	deliveries := `{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"first","date":"2026-12-01"}]}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[%s]}`, deliveries)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:ABC123"
	ids := []string{key, scanID(key, event{Description: "first", Date: "2026-12-01"})}
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", ids)
	require.NoError(t, err)
	mail := addMail(t, f, "late-mail", "Tracking ABC123", "<late@example.test>")
	deliveries = `{"carrier_code":"ups","tracking_number":"OTHER456","status_code":2}`
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	mailMessage, err := f.Store.GetMessageContext(t.Context(), mail)
	require.NoError(t, err)
	for _, id := range ids {
		require.NotZero(t, stored[id].ID)
		msg, err := f.Store.GetMessageContext(t.Context(), stored[id].ID)
		require.NoError(t, err)
		assert.Contains(t, msg.LinkedMessageIDs, mail)
		assert.Contains(t, mailMessage.LinkedMessageIDs, stored[id].ID)
	}
}

func TestClientAcceptsLargeDeliveryResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"description":"%s"}]}`, strings.Repeat("a", 8<<20))
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	deliveries, err := client.recent(t.Context())
	require.NoError(t, err)
	require.Len(t, deliveries, 1)
	assert.Len(t, deliveries[0].Description, 8<<20)
}

func TestSyncRestoresScanLinksWhenSearchFails(t *testing.T) {
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("the deferred-index setup uses SQLite")
	}
	mail := addMail(t, f, "mail", "Tracking 123456", "<mail@example.test>")
	events := `{"event":"A","date":"2026-12-01"},{"event":"B","date":"2026-12-02"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"123456","status_code":2,"events":[%s]}]}`, events)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	first, err := NewSyncer(f.Store, client, "parcel@example.test").Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:123456"
	a := scanID(key, event{Description: "A", Date: "2026-12-01"})
	b := scanID(key, event{Description: "B", Date: "2026-12-02"})
	c := scanID(key, event{Description: "C", Date: "2026-12-03"})
	before, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key, a, b})
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(before[b].Raw, &raw))
	delete(raw, "related")
	unlinked, err := json.Marshal(raw)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), `UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`, unlinked, before[b].ID)
	require.NoError(t, err)
	var seq int
	var name, path string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `PRAGMA database_list`).Scan(&seq, &name, &path))
	_, err = f.Store.DB().ExecContext(t.Context(), `INSERT INTO archive_metadata (key,value) VALUES ('fts_rebuild_required','1') ON CONFLICT(key) DO UPDATE SET value='1'`)
	require.NoError(t, err)
	reopened, err := store.OpenForTest(t.Context(), path)
	require.NoError(t, err)
	defer func() { assert.NoError(t, reopened.Close()) }()
	finish, err := reopened.PrepareSchemaForDaemonContext(t.Context())
	require.NoError(t, err)
	require.NotNil(t, finish)
	events = `{"event":"B","date":"2026-12-02"},{"event":"C","date":"2026-12-03"}`
	summary, err := NewSyncer(reopened, client, "parcel@example.test").Sync(t.Context())
	require.ErrorContains(t, err, "full-text search is unavailable")
	assert.Equal(t, 1, summary.Failed)
	after, err := reopened.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key, a, b, c})
	require.NoError(t, err)
	assert.Equal(t, before[a].Raw, after[a].Raw)
	var repaired map[string]any
	require.NoError(t, json.Unmarshal(after[b].Raw, &repaired))
	assert.NotEmpty(t, repaired["related"])
	for _, id := range []string{key, b, c} {
		require.NotZero(t, after[id].ID)
		msg, err := reopened.GetMessageContext(t.Context(), after[id].ID)
		require.NoError(t, err)
		assert.Contains(t, msg.LinkedMessageIDs, mail)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), "DROP TABLE messages_fts")
	require.NoError(t, err)
	summary, err = NewSyncer(f.Store, client, "parcel@example.test").Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, summary.Failed)
	strictAfter, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, after[key].Raw, strictAfter[key].Raw)
}

func TestSyncRetriesArchivedScanAfterPartialLinkFailure(t *testing.T) {
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("failure injection uses a SQLite trigger")
	}
	deliveries := `{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"first","date":"2026-12-01"}]}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[%s]}`, deliveries)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:ABC123"
	scan := scanID(key, event{Description: "first", Date: "2026-12-01"})
	stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key, scan})
	require.NoError(t, err)
	require.NotZero(t, stored[scan].ID)
	mail := addMail(t, f, "late-mail", "Tracking ABC123", "<late@example.test>")
	deliveries = ""
	_, err = f.Store.DB().ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_scan_link BEFORE UPDATE ON message_raw WHEN OLD.message_id = %d BEGIN SELECT RAISE(ABORT, 'scan write failed'); END`, stored[scan].ID))
	require.NoError(t, err)
	_, err = syncer.Sync(t.Context())
	require.ErrorContains(t, err, "scan write failed")
	message, err := f.Store.GetMessageContext(t.Context(), stored[key].ID)
	require.NoError(t, err)
	assert.Contains(t, message.LinkedMessageIDs, mail)
	_, err = f.Store.DB().ExecContext(t.Context(), `DROP TRIGGER fail_scan_link`)
	require.NoError(t, err)
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	message, err = f.Store.GetMessageContext(t.Context(), stored[scan].ID)
	require.NoError(t, err)
	assert.Contains(t, message.LinkedMessageIDs, mail)
}

func TestSyncDoesNotReplayMergedSourceCopies(t *testing.T) {
	f := storetest.New(t)
	response := `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"scan","date":"2026-12-01"}]}]}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, response) })
	old, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	syncer.accountEmail = "other@example.test"
	response = `{"success":true,"deliveries":[]}`
	dest, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	_, err = f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.SourceID, IntoSourceID: dest.SourceID})
	require.NoError(t, err)
	addMail(t, f, "late", "Tracking ABC123", "<late@example.test>")
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	stored, err := f.Store.StoredMessagesContext(t.Context(), dest.SourceID, "message_json", []string{"fedex:ABC123"})
	require.NoError(t, err)
	assert.Zero(t, stored["fedex:ABC123"].ID)
}

func TestSyncRetiresCompletedSavedBatchOnPersistentError(t *testing.T) {
	f := storetest.New(t)
	fetches := 0
	var onFetch func()
	response := `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"BAD1","status_code":2}]}`
	syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
		fetches++
		if onFetch != nil {
			onFetch()
		}
		_, _ = fmt.Fprint(w, response)
	})
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	bad, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{"fedex:BAD1"})
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), bad["fedex:BAD1"].ID)
	require.NoError(t, err)

	// Pause after fetching a batch that starts with the unreadable delivery and ends with a healthy one.
	fetches = 0
	response = `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"BAD1","status_code":2},{"carrier_code":"fedex","tracking_number":"GOOD2","status_code":2}]}`
	pausedCtx, preempt := jobctx.WithPreemption(t.Context())
	onFetch = preempt
	_, err = syncer.Sync(pausedCtx)
	onFetch = nil
	require.NoError(t, err)
	assert.Equal(t, 1, fetches)

	// Resume finishes the saved batch with the persistent error on BAD1, archives GOOD2, and retires the batch.
	response = `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"NEW3","status_code":2}]}`
	_, err = syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unreadable raw data")
	assert.Equal(t, 1, fetches)
	afterResume, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{"fedex:GOOD2"})
	require.NoError(t, err)
	assert.NotZero(t, afterResume["fedex:GOOD2"].ID)

	// The next sync polls Parcel again and archives NEW3 instead of reloading the retired batch.
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, fetches)
	afterNext, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{"fedex:NEW3"})
	require.NoError(t, err)
	assert.NotZero(t, afterNext["fedex:NEW3"].ID)
}
