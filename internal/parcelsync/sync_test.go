package parcelsync

import (
	"bytes"
	"context"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	testAccount = "owner@example.test"
	testSender  = "shipping@store.example.test"
	testPin     = "receiver.example.test"
)

func fakeParcel(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "synthetic-parcel-test-key", r.Header.Get("Api-Key"))
		if r.Method == http.MethodGet {
			assert.Equal(t, "/deliveries/", r.URL.Path)
			assert.Equal(t, "recent", r.URL.Query().Get("filter_mode"))
		} else {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/add-delivery/", r.URL.Path)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient("synthetic-parcel-test-key")
	require.NoError(t, err)
	client.base = server.URL
	return client
}

func serveDeliveries(t *testing.T, w http.ResponseWriter, deliveries ...delivery) {
	t.Helper()
	if deliveries == nil {
		deliveries = []delivery{}
	}
	assert.NoError(t, json.NewEncoder(w).Encode(reply{Success: new(true), Deliveries: deliveries}))
}

func readShipment(t *testing.T, st *store.Store, sourceID int64, key string) *store.APIMessage {
	t.Helper()
	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{key})
	require.NoError(t, err)
	require.NotZero(t, ids[key])
	msg, err := st.GetMessageContext(t.Context(), ids[key])
	require.NoError(t, err)
	return msg
}

func TestSyncArchivesCurrentStatusAndImmutableScans(t *testing.T) {
	st := testutil.NewTestStore(t)
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	scan := event{Description: "Out for Delivery", Date: "February 5, 2026 06:00", Location: "Example Town"}
	first := delivery{CarrierCode: "ups", TrackingNumber: "SYN00001", Description: "Example Order", StatusCode: new(4), Events: []event{scan, scan}, DateExpected: "February 6, 2026 08:00"}
	second := delivery{CarrierCode: "fedex", TrackingNumber: "SYN00001", Description: "Example Order", StatusCode: new(8), Events: []event{}}
	var deliveries atomic.Pointer[[]delivery]
	deliveries.Store(&[]delivery{first, first, second})
	var failReads atomic.Bool
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		if failReads.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		serveDeliveries(t, w, *deliveries.Load()...)
	})
	syncer := NewSyncer(st, client, testAccount, 0)
	syncer.now = func() time.Time { return now }

	firstRun, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, firstRun.Added)
	key := packageKey(first.CarrierCode, first.TrackingNumber)
	latest := readShipment(t, st, firstRun.SourceID, key)
	require.Len(t, latest.ImportedRecords, 1)
	assert.Equal(t, "out_for_delivery", latest.ImportedRecords[0].Fields["status"])
	assert.NotContains(t, latest.ImportedRecords[0].Fields, "expected_arrival_after")
	assert.Contains(t, latest.BodyText, first.DateExpected)
	eventKey := key + ":event:" + hashParts(scan.Date, scan.Description, scan.Location, scan.Additional)
	archivedScan := readShipment(t, st, firstRun.SourceID, eventKey)
	assert.Equal(t, now, archivedScan.SentAt.UTC())
	assert.Contains(t, archivedScan.BodyText, scan.Date)
	assert.Equal(t, latest.ConversationID, archivedScan.ConversationID)
	noScans := readShipment(t, st, firstRun.SourceID, packageKey(second.CarrierCode, second.TrackingNumber))
	assert.NotEqual(t, latest.ConversationID, noScans.ConversationID)
	assert.Equal(t, "label_created", noScans.ImportedRecords[0].Fields["status"])

	now = now.Add(time.Minute)
	replayed, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, replayed.Added)
	assert.Zero(t, replayed.Updated)
	assert.Equal(t, 3, replayed.Skipped)

	changed := first
	changed.StatusCode = new(0)
	changed.TimestampExpected = time.Date(2026, 2, 6, 15, 0, 0, 0, time.UTC).Unix()
	changed.DateExpected = "February 6, 2026 10:00"
	deliveries.Store(&[]delivery{first, changed})
	_, err = syncer.Sync(t.Context())
	require.ErrorContains(t, err, "conflicting rows")
	assert.Equal(t, "out_for_delivery", readShipment(t, st, firstRun.SourceID, key).ImportedRecords[0].Fields["status"])

	deliveries.Store(&[]delivery{changed})
	failReads.Store(true)
	_, err = syncer.Sync(t.Context())
	require.ErrorContains(t, err, "HTTP 503")
	failed, err := st.GetLatestSyncContext(t.Context(), firstRun.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, failed.Status)
	failReads.Store(false)
	final, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, final.Updated)
	assert.Zero(t, final.Added)
	updated := readShipment(t, st, firstRun.SourceID, key)
	assert.Equal(t, latest.ID, updated.ID)
	assert.Equal(t, "delivered", updated.ImportedRecords[0].Fields["status"])
	assert.Equal(t, "2026-02-06T15:00:00Z", updated.ImportedRecords[0].Fields["expected_arrival_after"])
	assert.Equal(t, archivedScan.ID, readShipment(t, st, firstRun.SourceID, eventKey).ID)

	completed, err := st.GetLatestSyncContext(t.Context(), firstRun.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCompleted, completed.Status)
}

func TestEnrollmentOptInAndMailSourceBoundary(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail := mailSource(t, st, testAccount)
	other := mailSource(t, st, "other@example.test")
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	posts := make(chan enrollment, 20)
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			serveDeliveries(t, w, delivery{CarrierCode: "ups", TrackingNumber: "SYN00006", StatusCode: new(0)})
			return
		}
		var payload enrollment
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		posts <- payload
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	readOnly := NewSyncer(st, client, testAccount, 0)
	readOnly.now = func() time.Time { return now }
	putMail(t, st, mail, now, "Your parcel has shipped", "SYN00001", jsonDelivery("UPS", "SYN00001", `"OrderInTransit"`), testPin)
	_, err := readOnly.Sync(t.Context())
	require.NoError(t, err)

	syncer := NewSyncer(st, client, testAccount, mail.ID).WithTrustedMailReceivers([]string{testPin})
	syncer.now = func() time.Time { return now }
	now = now.Add(time.Minute)
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Empty(t, posts)
	newDate := now.Add(time.Second)
	putMail(t, st, mail, now.Add(-time.Minute), "Your parcel has shipped", "SYN00002", jsonDelivery("UPS", "SYN00002", `"OrderInTransit"`), testPin)
	putMail(t, st, other, newDate, "Your parcel has shipped", "SYN00003", jsonDelivery("UPS", "SYN00003", `"OrderInTransit"`), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00004", jsonDelivery("UPS or FedEx", "SYN00004", `"OrderInTransit"`), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "Track your parcel", jsonDelivery("UPS", "SYN00005", `"OrderInTransit"`)+`<a href="https://store.example.test/?tracking=SYN00005">Track shipment</a>`, testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00006", jsonDelivery("UPS", "SYN00006", `"OrderInTransit"`), testPin)
	putMail(t, st, mail, newDate, "Votre colis a été livré", "SYN00007", jsonDelivery("UPS", "SYN00007", `"OrderInTransit"`), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00008", jsonDelivery("UPS", "SYN00008", `["OrderInTransit"]`), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00009", jsonDelivery("UPS", "SYN00009", `"OrderInTransit"`), "untrusted.example.test")
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00012", jsonDelivery("UPS", "SYN00012", `"OrderInTransit"`)+jsonDelivery("UPS", "SYN00012", `"OrderDelivered"`), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00013", jsonDelivery("UPS", "SYN00013", `"OrderInTransit"`)+jsonDelivery("FedEx", "SYN00013", `"OrderInTransit"`), testPin)
	putMail(t, st, mail, newDate, "Order confirmation", "Your order is preparing", `<script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"SYN-ORDER"}</script>`, testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00010", jsonDelivery("UPS", "SYN00010", `{"@type":"DeliveryEvent","name":"label created"}`), testPin)
	putMail(t, st, mail, newDate, "Votre colis a été expédié", "SYN00011", jsonDelivery("UPS", "SYN00011", ""), testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00014", jsonDelivery("UPS", "SYN00014", ""), testPin)
	putMail(t, st, mail, newDate.Add(time.Second), "Your parcel was delivered", "SYN00014", "", testPin)
	putMail(t, st, mail, newDate, "Your parcel has shipped", "SYN00015", jsonDelivery("UPS", "SYN00015", ""), testPin)
	putMail(t, st, mail, newDate.Add(time.Second), "Update", "SYN00015", jsonDelivery("UPS", "SYN00015", `"OrderDelivered"`), testPin)
	putMail(t, st, other, newDate.Add(time.Second), "Your parcel was delivered", "SYN00011", "", testPin)
	putMail(t, st, mail, newDate.Add(time.Second), "Your parcel was delivered", "SYN00010", "", "untrusted.example.test")
	now = now.Add(time.Minute)
	summary, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, summary.Enrolled)
	assert.GreaterOrEqual(t, summary.EnrollmentSkipped, 5)
	require.Len(t, posts, 2)
	assert.Equal(t, []enrollment{
		{TrackingNumber: "SYN00010", CarrierCode: "ups", Description: "Delivery from archived mail"},
		{TrackingNumber: "SYN00011", CarrierCode: "ups", Description: "Delivery from archived mail"},
	}, []enrollment{<-posts, <-posts})
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Empty(t, posts)
}

func TestDispatchRequiresVisibleNumber(t *testing.T) {
	msg := &store.APIMessage{Subject: "Your parcel has shipped", BodyText: "SYN00015", BodyHTML: jsonDelivery("UPS", "SYN00015", "")}
	for _, hidden := range []bool{false, true} {
		msg.HiddenTextPresent = hidden
		dispatches, note := dispatchesFromMail(msg)
		assert.Empty(t, dispatches)
		assert.NotEmpty(t, note)
		msg.BodyHTML += "<p>SYN00015</p>"
	}
}

func TestReadOnlySyncLinksMailWithoutEnrolling(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail := mailSource(t, st, testAccount)
	other := mailSource(t, st, "other@example.test")
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	const tracking, order = "SYN01234", "EXAMPLE-451"
	dispatch := strings.Replace(jsonDelivery("UPS", tracking, `"OrderInTransit"`), `}</script>`,
		`,"partOfOrder":{"orderNumber":"`+order+`"}}</script>`, 1)
	orderMarkup := `<script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"` + order + `"}</script>`
	orderID := putMail(t, st, mail, now, "Order confirmation", "Your order number is "+order, orderMarkup, "untrusted.example.test")
	dispatchID := putMail(t, st, mail, now, "Your parcel has shipped", tracking, dispatch, "untrusted.example.test")
	putMail(t, st, other, now, "Your parcel has shipped", tracking, dispatch, "untrusted.example.test")
	putMail(t, st, mail, now, "Another package", "SYN01235 "+order, jsonDelivery("UPS", "SYN01235", `"OrderInTransit"`)+orderMarkup, testPin)
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		serveDeliveries(t, w, delivery{CarrierCode: "ups", TrackingNumber: tracking, StatusCode: new(2)})
	})
	syncer := NewSyncer(st, client, testAccount, 0)
	syncer.now = func() time.Time { return now }
	result, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	archive := readShipment(t, st, result.SourceID, packageKey("ups", tracking))
	assert.ElementsMatch(t, []int64{orderID, dispatchID}, archive.LinkedMessageIDs)
	message, err := st.GetMessageContext(t.Context(), dispatchID)
	require.NoError(t, err)
	assert.Equal(t, []int64{archive.ID}, message.LinkedMessageIDs)

	now = now.Add(time.Minute)
	deliveredID := putMail(t, st, mail, now, "Your parcel was delivered", tracking, jsonDelivery("UPS", tracking, `"OrderDelivered"`), testPin)
	result, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated)
	archive = readShipment(t, st, result.SourceID, packageKey("ups", tracking))
	assert.ElementsMatch(t, []int64{orderID, dispatchID, deliveredID}, archive.LinkedMessageIDs)
}

func TestSyncHonorsAnExistingParcelSourceLock(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, testAccount)
	require.NoError(t, err)
	runID, err := st.StartSyncContext(t.Context(), source.ID, SourceType)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, st.FailSyncContext(context.WithoutCancel(t.Context()), runID, "end synthetic lock"))
	})
	client := fakeParcel(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.Fail(t, "busy Parcel sync reached the provider")
		serveDeliveries(t, w)
	})
	_, err = NewSyncer(st, client, testAccount, 0).Sync(t.Context())
	require.ErrorIs(t, err, store.ErrSyncAlreadyActive)
}

func TestEnrollmentReconcilesAmbiguousAttemptAcrossSyncers(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail := mailSource(t, st, testAccount)
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	const tracking = "SYN00041"
	var posts atomic.Int64
	var visibleAtParcel atomic.Bool
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			http.Error(w, "synthetic failure after accepting enrollment", http.StatusBadGateway)
			return
		}
		if visibleAtParcel.Load() {
			serveDeliveries(t, w, delivery{CarrierCode: "ups", TrackingNumber: tracking, StatusCode: new(8)})
			return
		}
		serveDeliveries(t, w)
	})
	newSyncer := func() *Syncer {
		syncer := NewSyncer(st, client, testAccount, mail.ID).WithTrustedMailReceivers([]string{testPin})
		syncer.now = func() time.Time { return now }
		return syncer
	}
	_, err := newSyncer().Sync(t.Context())
	require.NoError(t, err)
	now = now.Add(time.Minute)
	putMail(t, st, mail, now, "Your parcel has shipped", tracking, jsonDelivery("UPS", tracking, `"OrderInTransit"`), testPin)
	result, err := newSyncer().Sync(t.Context())
	require.ErrorContains(t, err, "outcome is unconfirmed")
	assert.Equal(t, 1, result.EnrollmentFailed)
	assert.EqualValues(t, 1, posts.Load())
	result, err = newSyncer().Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.EnrollmentSkipped)
	assert.EqualValues(t, 1, posts.Load())
	visibleAtParcel.Store(true)
	result, err = newSyncer().Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Added)
	receipt, err := st.GetSourceImportItemContext(t.Context(), result.SourceID, enrollmentProvider, packageKey("ups", tracking))
	require.NoError(t, err)
	assert.Equal(t, enrollmentConfirmed, receipt.Status)
}

func TestRequestBudgetCountsSuccessfulAndFailedCachedReads(t *testing.T) {
	st := testutil.NewTestStore(t)
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	var reads atomic.Int64
	client := fakeParcel(t, func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1)%2 == 0 {
			http.Error(w, "synthetic failure", http.StatusServiceUnavailable)
			return
		}
		serveDeliveries(t, w)
	})
	run := func() error {
		syncer := NewSyncer(st, client, testAccount, 0)
		syncer.now = func() time.Time { return now }
		_, err := syncer.Sync(t.Context())
		return err
	}
	for i := range 20 {
		err := run()
		if i%2 == 0 {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "HTTP 503")
		}
	}
	require.ErrorIs(t, run(), errRequestBudget)
	assert.EqualValues(t, 20, reads.Load())
	now = now.Add(time.Hour)
	require.NoError(t, run())
	assert.EqualValues(t, 21, reads.Load())
}

func TestEnrollmentBudgetCountsRefusalsAcrossSyncers(t *testing.T) {
	st := testutil.NewTestStore(t)
	mail := mailSource(t, st, testAccount)
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	var posts atomic.Int64
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			serveDeliveries(t, w)
			return
		}
		posts.Add(1)
		_, _ = w.Write([]byte(`{"success":false,"error_message":"unverified payload echoed by provider"}`))
	})
	run := func() (Summary, error) {
		syncer := NewSyncer(st, client, testAccount, mail.ID).WithTrustedMailReceivers([]string{testPin})
		syncer.now = func() time.Time { return now }
		return syncer.Sync(t.Context())
	}
	_, err := run()
	require.NoError(t, err)
	now = now.Add(time.Minute)
	for i := range 21 {
		tracking := fmt.Sprintf("SYN%05d", i)
		putMail(t, st, mail, now, "Your parcel has shipped", tracking, jsonDelivery("UPS", tracking, `"OrderInTransit"`), testPin)
	}
	summary, err := run()
	require.ErrorIs(t, err, errEnrollmentRefused)
	require.ErrorIs(t, err, errRequestBudget)
	assert.NotContains(t, err.Error(), "unverified payload")
	assert.Equal(t, 20, summary.EnrollmentFailed)
	assert.EqualValues(t, 20, posts.Load())
	_, err = run()
	require.ErrorIs(t, err, errRequestBudget)
	assert.EqualValues(t, 20, posts.Load())
	now = now.Add(24 * time.Hour)
	summary, err = run()
	require.ErrorIs(t, err, errEnrollmentRefused)
	assert.Equal(t, 1, summary.EnrollmentFailed)
	assert.EqualValues(t, 21, posts.Load())
}

func mailSource(t *testing.T, st *store.Store, account string) *store.Source {
	t.Helper()
	source, err := st.GetOrCreateSourceContext(t.Context(), "gmail", account)
	require.NoError(t, err)
	return source
}

func putMail(t *testing.T, st *store.Store, source *store.Source, sent time.Time, subject, text, markup, receiver string) int64 {
	t.Helper()
	sender, err := st.EnsureParticipantContext(t.Context(), testSender, "Shipping", "store.example.test")
	require.NoError(t, err)
	key := hashParts(source.Identifier, sent.Format(time.RFC3339Nano), subject, text, markup)
	messageID := key + "@example.test"
	id, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: key, MessageType: store.MessageTypeEmail,
			SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: sent, Valid: true},
			Subject: sql.NullString{String: subject, Valid: true}, RFC822MessageID: sql.NullString{String: messageID, Valid: true},
		},
		Conversation: &store.ConversationPersistData{SourceConversationID: key},
		BodyText:     sql.NullString{String: text, Valid: true},
		BodyHTML:     sql.NullString{String: "<p>" + text + "</p>" + markup, Valid: true},
		FTS:          &store.FTSDoc{Subject: subject, Body: text, FromAddr: testSender},
		RawMIME: []byte(strings.Join([]string{
			"From: " + testSender,
			"To: " + source.Identifier,
			"Authentication-Results: " + receiver + "; dmarc=pass header.from=store.example.test",
			"Subject: " + subject,
			"Message-ID: <" + messageID + ">",
			"Date: " + sent.Format(time.RFC1123Z),
			"", text,
		}, "\r\n")),
	})
	require.NoError(t, err)
	return id
}

func jsonDelivery(carrier, tracking, status string) string {
	if status != "" {
		status = `,"deliveryStatus":` + status
	}
	return fmt.Sprintf(`<script type="application/ld+json">{"@context":"https://schema.org","@type":"ParcelDelivery","carrier":{"name":%q},"trackingNumber":%q%s}</script>`, carrier, tracking, status)
}

func TestNewClientRejectsInvalidKeysWithoutEchoing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, key string }{
		{"empty", ""},
		{"spaces", "   "},
		{"newline", "synthetic-secret\nnext"},
		{"control", "synthetic-secret\x00key"},
		{"non_ascii", "synthetic-secret-é"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, err := NewClient(tc.key)
			require.Error(t, err)
			assert.Nil(t, client)
			assert.NotContains(t, err.Error(), "synthetic-secret")
		})
	}
}

func TestClientDoesNotFollowRedirectsOrLeakCredentials(t *testing.T) {
	t.Parallel()
	const secret = "synthetic-secret-parcel-key"

	var redirectHits atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		_, _ = w.Write([]byte(`{"success":true,"deliveries":[]}`))
	}))
	t.Cleanup(redirectTarget.Close)

	for _, tc := range []struct {
		name      string
		handler   http.HandlerFunc
		wantError string
	}{
		{
			name: "redirect_not_followed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
			},
			wantError: "HTTP 302",
		},
		{
			name: "http_error_drops_body_and_key",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "rejected "+secret, http.StatusUnauthorized)
			},
			wantError: "HTTP 401",
		},
		{
			name: "get_refused_drops_provider_message",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"success":false,"error_message":"provider detail ` + secret + `"}`))
			},
			wantError: "refused by Parcel",
		},
		{
			name: "missing_deliveries_list",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"success":true}`))
			},
			wantError: "missing delivery list",
		},
		{
			name: "malformed_json",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`not-json ` + secret))
			},
			wantError: "unreadable response",
		},
		{
			name: "oversized_response",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(bytes.Repeat([]byte("x"), maxResponseBytes+1))
			},
			wantError: "unreadable response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			t.Cleanup(server.Close)
			client, err := NewClient(secret)
			require.NoError(t, err)
			client.base = server.URL
			_, err = client.recent(t.Context())
			require.ErrorContains(t, err, tc.wantError)
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, err.Error(), "provider detail")
		})
	}
	assert.Zero(t, redirectHits.Load(), "Parcel API key must never be forwarded across HTTP redirects")
}

func TestEnrollmentValidationFailsClosedWhileArchivingReads(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T, st *store.Store) (int64, []string)
		wantErrMsg string
	}{
		{
			name: "missing_sender_auth_pins",
			setup: func(t *testing.T, st *store.Store) (int64, []string) {
				t.Helper()
				mail := mailSource(t, st, testAccount)
				return mail.ID, nil
			},
			wantErrMsg: "sender_auth receiver",
		},
		{
			name: "non_mail_source",
			setup: func(t *testing.T, st *store.Store) (int64, []string) {
				t.Helper()
				src, err := st.GetOrCreateSourceContext(t.Context(), "message_import", "custom")
				require.NoError(t, err)
				return src.ID, []string{testPin}
			},
			wantErrMsg: "Gmail, IMAP or Microsoft Mail",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			mailID, pins := tc.setup(t, st)
			var posts atomic.Int64
			client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
					_, _ = w.Write([]byte(`{"success":true}`))
					return
				}
				serveDeliveries(t, w, delivery{CarrierCode: "ups", TrackingNumber: "SYN00099", StatusCode: new(2)})
			})
			syncer := NewSyncer(st, client, testAccount, mailID).WithTrustedMailReceivers(pins)
			syncer.now = func() time.Time { return now }
			summary, err := syncer.Sync(t.Context())
			require.ErrorContains(t, err, tc.wantErrMsg)
			assert.Equal(t, 1, summary.Added, "read-only deliveries should still be archived")
			assert.Zero(t, posts.Load(), "misconfigured enrollment must never POST to Parcel")
		})
	}
}

func TestEnrollmentDisableClearsCursorBeforeReenable(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	mail := mailSource(t, st, testAccount)
	now := time.Date(2026, 2, 5, 12, 0, 0, 0, time.UTC)
	posts := make(chan enrollment, 4)
	client := fakeParcel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			serveDeliveries(t, w)
			return
		}
		var payload enrollment
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		posts <- payload
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	run := func(enrollSource int64) {
		t.Helper()
		syncer := NewSyncer(st, client, testAccount, enrollSource).WithTrustedMailReceivers([]string{testPin})
		syncer.now = func() time.Time { return now }
		_, err := syncer.Sync(t.Context())
		require.NoError(t, err)
	}

	// Enable enrollment, then turn it off.
	run(mail.ID)
	now = now.Add(time.Minute)
	run(0)

	// Mail arriving while enrollment is disabled must never be back-enrolled
	// when enrollment is later re-enabled.
	now = now.Add(time.Minute)
	putMail(t, st, mail, now, "Your parcel has shipped", "SYN00071", jsonDelivery("UPS", "SYN00071", `"OrderInTransit"`), testPin)
	now = now.Add(time.Minute)
	run(mail.ID)
	assert.Empty(t, posts)

	// Dispatches arriving after re-enable enroll normally.
	now = now.Add(time.Minute)
	putMail(t, st, mail, now, "Your parcel has shipped", "SYN00072", jsonDelivery("UPS", "SYN00072", `"OrderInTransit"`), testPin)
	now = now.Add(time.Minute)
	run(mail.ID)
	require.Len(t, posts, 1)
	assert.Equal(t, "SYN00072", (<-posts).TrackingNumber)
}

func TestSyncPreemptionPausesWithoutFailure(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	var hits atomic.Int64
	client := fakeParcel(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		serveDeliveries(t, w)
	})
	ctx, preempt := jobctx.WithPreemption(t.Context())
	preempt()
	summary, err := NewSyncer(st, client, testAccount, 0).Sync(ctx)
	require.NoError(t, err)
	assert.Zero(t, hits.Load(), "preempted sync must yield before calling Parcel")
	latest, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusPaused, latest.Status)
}

func TestClientReadsFromAServerThatOffersHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("request used %s, want HTTP/1.1", r.Proto)
		}
		_, _ = w.Write([]byte(`{"success":true,"deliveries":[]}`))
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client, err := NewClient("synthetic-parcel-test-key")
	if err != nil {
		t.Fatal(err)
	}
	client.base = server.URL
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok {
		t.Fatal("client transport is not *http.Transport")
	}
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	transport.TLSClientConfig.RootCAs = pool
	if _, err := client.recent(t.Context()); err != nil {
		t.Fatalf("recent: %v", err)
	}
}
