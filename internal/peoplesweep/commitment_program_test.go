package peoplesweep

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseCommitmentsCitesTheAuthorsOwnWords(t *testing.T) {
	const body = "Olá — I'll send the\nsigned contract by 2026-10-23.\n> I'll pay you.\nBye"
	source := CommitmentSource{
		MessageID: 7, BodySHA256: "h", Body: body,
		Authored: strings.Replace(body, "> I'll pay you.", "               ", 1),
	}
	date := "2026-10-23"
	for _, tt := range []struct {
		name, promise string
		want          []CommitmentPromise
	}{
		{"wrapped line", `{"message":"m7","quote":"I'll send the signed contract by 2026-10-23.","summary":" Send contract ","due_on":"2026-10-23"}`,
			[]CommitmentPromise{{Summary: "Send contract", Quote: "I'll send the\nsigned contract by 2026-10-23.", Start: 6, End: 50, DueOn: &date}}},
		{"date the quote does not state", `{"message":"m7","quote":"I'll send the","summary":"Send","due_on":"2026-10-23"}`,
			[]CommitmentPromise{{Summary: "Send", Quote: "I'll send the", Start: 6, End: 19}}},
		{"quoted history", `{"message":"m7","quote":"I'll pay you.","summary":"Pay","due_on":null}`, nil},
		{"passage across quoted history", `{"message":"m7","quote":"2026-10-23. Bye","summary":"Bye","due_on":null}`, nil},
		{"words the author did not write", `{"message":"m7","quote":"I'll send the invoice","summary":"Send","due_on":null}`, nil},
		{"unknown message", `{"message":"m8","quote":"I'll send the","summary":"Send","due_on":null}`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reads, err := ParseCommitments(jsontext.Value(`{"promises":[`+tt.promise+`,`+tt.promise+`]}`), []CommitmentSource{source})
			require.NoError(t, err)
			assert.Equal(t, []CommitmentRead{{MessageID: 7, BodySHA256: "h", Promises: tt.want}}, reads)
		})
	}
	_, err := ParseCommitments(jsontext.Value(`{"promises":"none"}`), []CommitmentSource{source})
	require.Error(t, err)
}

func TestCommitmentBatchFillsOneProviderCall(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	source := func(id int64, text string) CommitmentSource {
		return CommitmentSource{MessageID: id, Body: text, Authored: text, SentAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	}
	add := func(b *CommitmentBatch, s CommitmentSource) bool {
		fits, err := b.Add(s)
		require.NoError(err)
		return fits
	}
	items := &CommitmentBatch{MaxItems: 2, MaxBytes: 1024}
	assert.True(add(items, source(1, "a")))
	assert.True(add(items, source(2, "b")))
	assert.False(add(items, source(3, "c")))

	bytes := &CommitmentBatch{MaxItems: 10, MaxBytes: 1024}
	assert.True(add(bytes, source(1, strings.Repeat("a", 600))))
	assert.False(add(bytes, source(2, strings.Repeat("b", 600))))

	// The largest allowed settings still make a request the runner accepts, and
	// a message too long for one call is read from its start.
	cfg := CommitmentConfig{MaxItems: 2000, MaxBytes: 120 << 10, MaxOutputTokens: 1}
	full := &CommitmentBatch{MaxItems: cfg.MaxItems, MaxBytes: cfg.MaxBytes}
	assert.True(add(full, source(1, "I'll start. "+strings.Repeat("\u0001é", 100<<10))))
	assert.False(add(full, source(2, "more")))
	many := &CommitmentBatch{MaxItems: cfg.MaxItems, MaxBytes: cfg.MaxBytes}
	id := int64(1 << 40)
	for add(many, source(id, "short text")) {
		id++
	}
	for _, batch := range []*CommitmentBatch{full, many} {
		request, err := commitmentRequest(batch.Sources, cfg)
		require.NoError(err)
		_, err = validateStructuredRequest(request, false)
		require.NoError(err)
		assert.Contains(request.InputText, batch.Sources[0].Authored[:9])
	}
}
