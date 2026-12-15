package parcelsync

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSyncDatesAndDispatchLinks(t *testing.T) {
	f := storetest.New(t)
	addMail := func(subject string, n int) int64 {
		id := f.NewMessage().WithSourceMessageID(fmt.Sprintf("mail-%d", n)).WithSubject(subject).Create(t, f.Store)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), fmt.Sprintf("<mail-%d@example.test>", n), id)
		require.NoError(t, err)
		require.NoError(t, f.Store.UpsertFTS(id, subject, "", "", "", ""))
		return id
	}
	matching := addMail("Tracking 385900000000.", 0)
	bodyMail := f.NewMessage().WithSourceMessageID("body-mail").WithSubject("Your order shipped").Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), "<body@example.test>", bodyMail)
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertMessageBody(bodyMail, sql.NullString{String: "Your FedEx tracking number is 385900000000.", Valid: true}, sql.NullString{}))
	require.NoError(t, f.Store.UpsertFTS(bodyMail, "Your order shipped", "Your FedEx tracking number is 385900000000.", "", "", ""))
	for i := 1; i <= 60; i++ {
		addMail(fmt.Sprintf("Tracking 385900000000%d", i), i)
	}
	date := "unreadable"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "recent", r.URL.Query().Get("filter_mode"))
		assert.Equal(t, "key", r.Header.Get("api-key"))
		_, _ = fmt.Fprintf(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2,"events":[{"event":"first","date":"December 1, 2026 10:00"},{"event":"second","date":"%s"}]}]}`, date)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	syncer := NewSyncer(f.Store, client, "parcel@example.test")
	syncer.loc, err = time.LoadLocation("America/Toronto")
	require.NoError(t, err)
	syncer.now = func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) }
	first, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unrecognized Parcel date")
	assert.Equal(t, 1, first.Failed)
	key := "fedex:385900000000"
	found, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_import", []string{key})
	require.NoError(t, err)
	require.NotZero(t, found[key].ID)
	assert.Equal(t, time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), found[key].SentAt.Time.UTC())
	msg, err := f.Store.GetMessageContext(t.Context(), found[key].ID)
	require.NoError(t, err)
	assert.Contains(t, msg.LinkedMessageIDs, matching)
	assert.Contains(t, msg.LinkedMessageIDs, bodyMail)
	for i := 61; i <= 120; i++ {
		addMail("Tracking 385900000000.", i)
	}
	date = "December 3, 2026 04:40"
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Added)
	msg, err = f.Store.GetMessageContext(t.Context(), found[key].ID)
	require.NoError(t, err)
	assert.Len(t, msg.LinkedMessageIDs, 62)
	scans, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_import", []string{key + ":event:" + hashParts("December 1, 2026 10:00", "first", "", "")[:16], key + ":event:" + hashParts(date, "second", "", "")[:16]})
	require.NoError(t, err)
	var times []time.Time
	for _, scan := range scans {
		times = append(times, scan.SentAt.Time.UTC())
	}
	assert.ElementsMatch(t, []time.Time{time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 9, 40, 0, 0, time.UTC)}, times)
	third, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, third.Added)
	assert.Zero(t, third.Updated)
}

func TestSyncTrackingFormatsAndStoredCompatibility(t *testing.T) {
	for _, tracking := range []string{"1234 5678 9012", "ABC1234"} {
		t.Run(tracking, func(t *testing.T) {
			f := storetest.New(t)
			subject := "Tracking " + tracking
			id := f.NewMessage().WithSourceMessageID("mail").WithSubject(subject).Create(t, f.Store)
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), "<mail@example.test>", id)
			require.NoError(t, err)
			require.NoError(t, f.Store.UpsertFTS(id, subject, "", "", "", ""))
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
	assert.Equal(t, 1, next.Added)
	after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, id, after[key].ID)
	assert.Nil(t, after[key].Raw)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_raw (message_id, raw_data, raw_format, compression) VALUES (?, ?, ?, ?)`), id, []byte("not json"), "message_json", "")
	require.NoError(t, err)
	scan = `{"event":"second scan","date":"December 4, 2026 04:40"}`
	corrupt, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "unreadable raw data")
	assert.Equal(t, 1, corrupt.Failed)
	assert.Equal(t, 1, corrupt.Added)
	after, err = f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, []byte("not json"), after[key].Raw)
}

func TestSyncKeepsLinksWhenSearchFails(t *testing.T) {
	f := storetest.New(t)
	id := f.NewMessage().WithSourceMessageID("mail").WithSubject("Tracking 385900000000").Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), "<mail@example.test>", id)
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertFTS(id, "Tracking 385900000000", "", "", "", ""))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2}]}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	syncer := NewSyncer(f.Store, client, "parcel@example.test")
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	key := "fedex:385900000000"
	before, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	if f.Store.IsPostgreSQL() {
		t.Skip("the broken-index setup uses SQLite")
	}
	_, err = f.Store.DB().ExecContext(t.Context(), "DROP TABLE messages_fts")
	require.NoError(t, err)
	second, err := syncer.Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, second.Failed)
	after, err := f.Store.StoredMessagesContext(t.Context(), first.SourceID, "message_json", []string{key})
	require.NoError(t, err)
	assert.Equal(t, before[key].Raw, after[key].Raw)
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

func TestPostgresSearchBodyLimit(t *testing.T) {
	f := storetest.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL text indexing limit")
	}
	id := f.NewMessage().WithSourceMessageID("long-body").WithSubject("Order shipped").Create(t, f.Store)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET message_type = 'email', rfc822_message_id = ? WHERE id = ?`), "<long@example.test>", id)
	require.NoError(t, err)
	body := strings.Repeat("ordinary ", 70000) + " 385900000000"
	require.NoError(t, f.Store.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
	require.NoError(t, f.Store.UpsertFTS(id, "Order shipped", body, "", "", ""))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[{"carrier_code":"fedex","tracking_number":"385900000000","status_code":2}]}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	summary, err := NewSyncer(f.Store, client, "parcel@example.test").Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, summary.Failed)
	stored, err := f.Store.StoredMessagesContext(t.Context(), summary.SourceID, "message_json", []string{"fedex:385900000000"})
	require.NoError(t, err)
	msg, err := f.Store.GetMessageContext(t.Context(), stored["fedex:385900000000"].ID)
	require.NoError(t, err)
	assert.Empty(t, msg.LinkedMessageIDs)
}

func TestScheduledFollowupReadsParcelAgain(t *testing.T) {
	f := storetest.New(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reads.Add(1)
		started <- struct{}{}
		if n == 1 {
			<-release
		}
		_, _ = fmt.Fprint(w, `{"success":true,"deliveries":[]}`)
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(t, err)
	client.base = server.URL
	syncer := NewSyncer(f.Store, client, "parcel@example.test")
	sched := scheduler.New(func(context.Context, string) error { return nil })
	defer func() { unblock(); <-sched.Stop().Done() }()
	require.NoError(t, sched.AddJob(scheduler.Job{Name: "parcel", Schedule: "0 0 1 1 *", Run: func(ctx context.Context) error { _, err := syncer.Sync(ctx); return err }}))
	disposition, err := sched.StartJob("parcel", true)
	require.NoError(t, err)
	assert.Equal(t, scheduler.JobStarted, disposition)
	<-started
	disposition, err = sched.StartJob("parcel", true)
	require.NoError(t, err)
	assert.Equal(t, scheduler.JobPending, disposition)
	unblock()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "follow-up did not read Parcel")
	}
	assert.Equal(t, int32(2), reads.Load())
}
