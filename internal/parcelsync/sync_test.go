package parcelsync

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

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

func TestSyncDatesAndDispatchLinks(t *testing.T) {
	f := storetest.New(t)
	matching := addMail(t, f, "mail-0", "Tracking 385900000000.", "<mail-0@example.test>")
	bodyMail := f.NewMessage().WithSourceMessageID("body-mail").WithSubject("Your order shipped").Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), "<body@example.test>", bodyMail)
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertMessageBody(bodyMail, sql.NullString{String: "Your FedEx tracking number is 385900000000.", Valid: true}, sql.NullString{}))
	require.NoError(t, f.Store.UpsertFTS(bodyMail, "Your order shipped", "Your FedEx tracking number is 385900000000.", "", "", ""))
	addMail(t, f, "mail-1", "Tracking 3859000000001", "<mail-1@example.test>")
	date := "unreadable"
	syncer := newSyncer(t, f, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[{"event":"first","date":"December 1, 2026 10:00"},{"event":"second","date":"%s"}]}]}`, date)
	})
	syncer.loc, err = time.LoadLocation("America/Toronto")
	require.NoError(t, err)
	first, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unrecognized Parcel date")
	assert.Equal(t, 1, first.Failed)
	key := "fedex:385900000000"
	found, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_import", []string{key})
	require.NoError(t, err)
	require.NotZero(t, found[key].ID)
	assert.Equal(t, time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), found[key].SentAt.Time.UTC())
	unrecognizedID := scanID(key, event{Description: "second", Date: date})
	unrecognized, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{unrecognizedID})
	require.NoError(t, err)
	require.NotZero(t, unrecognized[unrecognizedID].ID)
	assert.Equal(t, found[key].SentAt.Time.UTC(), unrecognized[unrecognizedID].SentAt.Time.UTC())
	assert.Contains(t, string(unrecognized[unrecognizedID].Raw), `"date":"unreadable"`)
	repeated, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unrecognized Parcel date")
	assert.Zero(t, repeated.Updated)
	again, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{unrecognizedID})
	require.NoError(t, err)
	assert.Equal(t, unrecognized[unrecognizedID].SentAt.Time, again[unrecognizedID].SentAt.Time)
	msg, err := f.Store.GetMessageContext(t.Context(), found[key].ID)
	require.NoError(t, err)
	assert.Contains(t, msg.LinkedMessageIDs, matching)
	assert.Contains(t, msg.LinkedMessageIDs, bodyMail)
	addMail(t, f, "mail-2", "Tracking 385900000000.", "<mail-2@example.test>")
	date = "December 3, 2026 04:40"
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Added)
	msg, err = f.Store.GetMessageContext(t.Context(), found[key].ID)
	require.NoError(t, err)
	assert.Len(t, msg.LinkedMessageIDs, 3)
	scans, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_import", []string{key + ":event:" + hashParts("December 1, 2026 10:00", "first", "", "")[:16], key + ":event:" + hashParts(date, "second", "", "")[:16]})
	require.NoError(t, err)
	var times []time.Time
	for _, scan := range scans {
		scanMsg, err := f.Store.GetMessageContext(t.Context(), scan.ID)
		require.NoError(t, err)
		assert.Len(t, scanMsg.LinkedMessageIDs, 3)
		assert.Contains(t, scanMsg.LinkedMessageIDs, matching)
		mail, err := f.Store.GetMessageContext(t.Context(), matching)
		require.NoError(t, err)
		assert.Contains(t, mail.LinkedMessageIDs, scan.ID)
		times = append(times, scan.SentAt.Time.UTC())
	}
	assert.ElementsMatch(t, []time.Time{time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 9, 40, 0, 0, time.UTC)}, times)
	third, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, third.Added)
	assert.Zero(t, third.Updated)
}

func TestSyncLinksProviderDeletedDispatchMail(t *testing.T) {
	f := storetest.New(t)
	subject := "Tracking ABC123"
	mail := addMail(t, f, "deleted-mail", subject, "<deleted@example.test>")
	require.NoError(t, f.Store.MarkMessageDeleted(f.Source.ID, "deleted-mail"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC123","status_code":2,"events":[{"event":"scan","date":"2026-12-01"}]}]}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	summary, err := NewSyncer(f.Store, client, "parcel@example.test").Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:ABC123"
	ids := []string{key, scanID(key, event{Description: "scan", Date: "2026-12-01"})}
	stored, err := f.Store.StoredMessagesContext(t.Context(), summary.SourceID, "message_import", ids)
	require.NoError(t, err)
	for _, id := range ids {
		require.NotZero(t, stored[id].ID)
		message, err := f.Store.GetMessageContext(t.Context(), stored[id].ID)
		require.NoError(t, err)
		assert.Contains(t, message.LinkedMessageIDs, mail)
	}
}

func TestSyncTrackingFormatsAndStoredCompatibility(t *testing.T) {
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
	for _, tracking := range []string{"1234 5678 9012", "ABC1234"} {
		t.Run(tracking, func(t *testing.T) {
			f := storetest.New(t)
			subject := "Tracking " + strings.ReplaceAll(tracking, " ", "")
			id := addMail(t, f, "mail", subject, "<mail@example.test>")
			status := 2
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":%q,"status_code":%d}]}`, tracking, status)
			}))
			defer server.Close()
			client, err := NewClient("key")
			require.NoError(t, err)
			client.base = server.URL
			syncer := NewSyncer(f.Store, client, "parcel@example.test")
			first, err := syncer.Sync(t.Context())
			require.NoError(t, err)
			key := packageKey("fedex", tracking)
			stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
			require.NoError(t, err)
			msg, err := f.Store.GetMessageContext(t.Context(), stored[key].ID)
			require.NoError(t, err)
			assert.Contains(t, msg.LinkedMessageIDs, id)
			status = 0
			_, err = syncer.Sync(t.Context())
			require.NoError(t, err)
			updated, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
			require.NoError(t, err)
			assert.Equal(t, stored[key].ID, updated[key].ID)
			assert.Contains(t, string(updated[key].Raw), "delivered")
			future := []byte(strings.Replace(string(updated[key].Raw), "{", `{"future_field":true,`, 1))
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), future, stored[key].ID)
			require.NoError(t, err)
			status = 2
			_, err = syncer.Sync(t.Context())
			require.ErrorContains(t, err, "unreadable raw data")
			after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
			require.NoError(t, err)
			assert.Equal(t, future, after[key].Raw)
		})
	}
}

func TestClientRefusalAndRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "recent", r.URL.Query().Get("filter_mode"))
		assert.Equal(t, "key", r.Header.Get("api-key"))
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
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_raw (message_id, raw_data, raw_format, compression) VALUES (?, ?, ?, ?)`), id, []byte("not json"), "message_json", "")
	require.NoError(t, err)
	scan = `{"event":"second scan","date":"December 4, 2026 04:40"}`
	corrupt, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unreadable raw data")
	assert.Equal(t, 1, corrupt.Failed)
	assert.Zero(t, corrupt.Added)
	after, err = f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, []byte("not json"), after[key].Raw)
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
	transport := client.http.Transport.(*http.Transport)
	transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	_, err = client.recent(t.Context())
	require.NoError(t, err)
}

func TestSyncDoesNotOverwriteUnreadableStoredRecords(t *testing.T) {
	for _, kind := range []string{statusMessageType, eventMessageType} {
		t.Run(kind, func(t *testing.T) {
			f := storetest.New(t)
			syncer := newSyncer(t, f, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC","status_code":2,"events":[{"event":"first","date":"2026-12-01"},{"event":"second","date":"2026-12-02"}]}]}`)
			})
			first, err := syncer.Sync(t.Context())
			require.NoError(t, err)
			key := "fedex:ABC"
			a := scanID(key, event{Description: "first", Date: "2026-12-01"})
			b := scanID(key, event{Description: "second", Date: "2026-12-02"})
			ids := []string{key, a, b}
			stored, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", ids)
			require.NoError(t, err)
			target := key
			if kind == eventMessageType {
				target = a
			}
			var raw map[string]any
			require.NoError(t, json.Unmarshal(stored[target].Raw, &raw))
			metadata := raw["metadata"].(map[string]any)
			metadata["future_key"] = "preserve"
			future, err := json.Marshal(raw)
			require.NoError(t, err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), future, stored[target].ID)
			require.NoError(t, err)
			summary, err := syncer.Sync(t.Context())
			require.ErrorContains(t, err, "unreadable raw data")
			assert.Equal(t, 1, summary.Failed)
			if kind == eventMessageType {
				assert.ErrorContains(t, err, a)
				assert.Equal(t, 2, summary.Skipped)
			}
			after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", ids)
			require.NoError(t, err)
			assert.Equal(t, future, after[target].Raw)
		})
	}
}

func TestSyncLinksOmittedScanAndRefusesNewerWriter(t *testing.T) {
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
	for _, id := range ids {
		t.Run(id, func(t *testing.T) {
			before, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{id})
			require.NoError(t, err)
			var raw map[string]any
			require.NoError(t, json.Unmarshal(before[id].Raw, &raw))
			raw["metadata"].(map[string]any)["writer_version"] = storedVersion + 1
			raw["body_text"] = "newer writer's detail"
			future, err := json.Marshal(raw)
			require.NoError(t, err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), future, stored[id].ID)
			require.NoError(t, err)
			_, err = syncer.Sync(t.Context())
			require.ErrorContains(t, err, "unreadable raw data")
			after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{id})
			require.NoError(t, err)
			assert.Equal(t, future, after[id].Raw)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_raw SET raw_data = ?, compression = '' WHERE message_id = ?`), before[id].Raw, stored[id].ID)
			require.NoError(t, err)
		})
	}
}

func TestSyncLetterOnlyTracking(t *testing.T) {
	f := storetest.New(t)
	var mail []int64
	for i, subject := range []string{"Tracking ABC", "Tracking ABCD"} {
		id := addMail(t, f, fmt.Sprintf("mail-%d", i), subject, fmt.Sprintf("<mail-%d@example.test>", i))
		mail = append(mail, id)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"ABC","status_code":2}]}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	summary, err := NewSyncer(f.Store, client, "parcel@example.test").Sync(t.Context())
	require.NoError(t, err)
	found, err := f.Store.StoredMessagesContext(t.Context(), summary.SourceID, "message_json", []string{"fedex:ABC"})
	require.NoError(t, err)
	msg, err := f.Store.GetMessageContext(t.Context(), found["fedex:ABC"].ID)
	require.NoError(t, err)
	assert.Contains(t, msg.LinkedMessageIDs, mail[0])
	assert.NotContains(t, msg.LinkedMessageIDs, mail[1])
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
	defer reopened.Close()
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
