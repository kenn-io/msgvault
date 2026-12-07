package emailpush

import (
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// testHandle is the part of testing.TB that helpers need and *rapid.T also
// provides, so property checks can pass their rapid handle.
type testHandle interface {
	require.TestingT
	Helper()
}

func encodedNotification(tb testHandle, email, history string) string {
	tb.Helper()
	data, err := json.Marshal(map[string]string{"emailAddress": email, "historyId": history})
	require.NoError(tb, err)
	return base64.StdEncoding.EncodeToString(data)
}

func TestNotificationAcceptsPositiveHistory(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		id := rapid.Uint64Range(1, math.MaxUint64).Draw(rt, "id")
		history := strconv.FormatUint(id, 10)
		got, err := ParseNotification(encodedNotification(rt, "synthetic@example.com", history), "synthetic@example.com")
		require.NoError(rt, err)
		assert.Equal(rt, Notification{EmailAddress: "synthetic@example.com", HistoryID: history}, got)
	})
}

func TestNotificationRejectsForeignAccount(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		id := rapid.Uint64Range(1, math.MaxUint64).Draw(rt, "id")
		suffix := rapid.Uint64Range(0, math.MaxUint64).Draw(rt, "suffix")
		_, err := ParseNotification(encodedNotification(rt, fmt.Sprintf("foreign%d@example.com", suffix), strconv.FormatUint(id, 10)), "synthetic@example.com")
		require.ErrorIs(rt, err, ErrForeignNotification)
		assert.NotContains(rt, err.Error(), "@example.com")
	})
}

func TestNotificationRejectsNondecimalHistory(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		hostile := rapid.StringN(0, 80, -1).Draw(rt, "hostile")
		_, err := ParseNotification(encodedNotification(rt, "synthetic@example.com", "x"+hostile), "synthetic@example.com")
		require.ErrorIs(rt, err, ErrInvalidNotification)
	})
}

func TestNotificationGmailAliases(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Uint64Range(1, math.MaxUint64).Draw(rt, "n")
		alias := fmt.Sprintf("Synthetic.User+tag%d@googlemail.com", n)
		got, err := ParseNotification(encodedNotification(rt, alias, "123"), "syntheticuser@gmail.com")
		require.NoError(rt, err)
		assert.Equal(rt, alias, got.EmailAddress)
		assert.Equal(rt, "123", got.HistoryID)
	})
}

func TestNotificationRejectsMalformed(t *testing.T) {
	requirements := require.New(t)
	for _, body := range []string{
		`null`, `[]`, `{}`, `{"emailAddress":"synthetic@example.com","historyId":1}`,
		`{"emailAddress":"synthetic@example.com","historyId":"0"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"-1"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"+1"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"1.0"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"18446744073709551616"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"1","historyId":"2"}`,
		`{"emailAddress":"synthetic@example.com","historyId":"1"} {}`,
		`{"emailAddress":"synthetic@example.com","historyId":"1","other":true}`,
		`{"emailAddress":"synthetic@example.com ","historyId":"1"}`,
		`{"emailAddress":"","historyId":"1"}`,
	} {
		t.Run(body, func(t *testing.T) {
			_, err := ParseNotification(base64.StdEncoding.EncodeToString([]byte(body)), "synthetic@example.com")
			require.Error(t, err)
		})
	}
	_, err := ParseNotification("!notbase64", "synthetic@example.com")
	requirements.ErrorIs(err, ErrInvalidNotification)
	_, err = ParseNotification(encodedNotification(t, "synthetic@example.com", "1"), "")
	requirements.Error(err)
	_, err = ParseNotification(strings.Repeat("A", MaxNotificationBytes*2), "synthetic@example.com")
	requirements.ErrorIs(err, ErrInvalidNotification)
	// Encoded length can pass the first check while the decoded payload exceeds its bound.
	body := strings.Repeat(" ", MaxNotificationBytes+1)
	_, err = ParseNotification(base64.StdEncoding.EncodeToString([]byte(body)), "synthetic@example.com")
	requirements.ErrorIs(err, ErrInvalidNotification)
}

func TestNotificationBase64VariantsAgree(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Uint64Range(1, math.MaxUint64).Draw(rt, "n")
		payload, err := json.Marshal(Notification{EmailAddress: "synthetic@example.com", HistoryID: strconv.FormatUint(n, 10)})
		require.NoError(rt, err)
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			got, err := ParseNotification(encoding.EncodeToString(payload), "synthetic@example.com")
			require.NoError(rt, err)
			assert.Equal(rt, strconv.FormatUint(n, 10), got.HistoryID)
		}
	})
}

func TestNotificationPayloadBoundaryProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		id := rapid.Uint64Range(1, math.MaxUint64).Draw(rt, "id")
		want := Notification{EmailAddress: "synthetic@example.com", HistoryID: strconv.FormatUint(id, 10)}
		body, err := json.Marshal(want)
		require.NoError(rt, err)
		size := rapid.IntRange(len(body), MaxNotificationBytes).Draw(rt, "size")
		body = append(body, []byte(strings.Repeat(" ", size-len(body)))...)
		encoding := rapid.SampledFrom([]*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding}).Draw(rt, "encoding")
		got, err := ParseNotification(encoding.EncodeToString(body), want.EmailAddress)
		require.NoError(rt, err)
		assert.Equal(rt, want, got)
	})
}

func TestNotificationRejectsOversizedValidJSONProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		extra := rapid.IntRange(1, MaxNotificationBytes).Draw(rt, "extra")
		body := []byte(`{"emailAddress":"synthetic@example.com","historyId":"1"}`)
		body = append(body, []byte(strings.Repeat(" ", MaxNotificationBytes+extra-len(body)))...)
		got, err := ParseNotification(base64.StdEncoding.EncodeToString(body), "synthetic@example.com")
		require.ErrorIs(rt, err, ErrInvalidNotification)
		assert.Zero(rt, got)
	})
}
