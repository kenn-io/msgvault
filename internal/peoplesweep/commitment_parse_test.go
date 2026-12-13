package peoplesweep_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func TestParseCommitments(t *testing.T) {
	t.Parallel()
	eventAt := time.Date(2026, 10, 19, 15, 0, 0, 0, time.UTC)
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	makeWindow := func(text string, start int64, dir string) peoplesweep.CommitmentWindow {
		return peoplesweep.CommitmentWindow{
			PersonID: 42,
			Now:      now,
			Timezone: "UTC",
			Sources: []peoplesweep.CommitmentSource{{
				ID:            "m10",
				MessageID:     10,
				Direction:     dir,
				Text:          text,
				Start:         start,
				EventTime:     eventAt,
				RecordedTime:  eventAt,
				ContentSHA256: "abc123",
			}},
		}
	}

	marshal := func(t *testing.T, promises any) jsontext.Value {
		t.Helper()
		b, err := json.Marshal(map[string]any{"promises": promises})
		require.NoError(t, err)
		return jsontext.Value(b)
	}

	t.Run("accepts verified quote with original rune offsets and exact ISO due date", func(t *testing.T) {
		body := "Héllo — I'll send the deck by 2026-10-23."
		quote := "I'll send the deck by 2026-10-23."
		start := int64(5 + utf8.RuneCountInString("Héllo — "))
		end := start + int64(utf8.RuneCountInString(quote))

		parsed, err := peoplesweep.ParseCommitments(marshal(t, []map[string]any{{
			"source_id":  "m10",
			"quote":      quote,
			"start":      start,
			"end":        end,
			"direction":  peoplesweep.CommitmentOwedBy,
			"summary":    "Send the deck",
			"due_on":     "2026-10-23",
			"due_phrase": "by 2026-10-23",
		}}), makeWindow(body, 5, peoplesweep.CommitmentOwedBy))
		require.NoError(t, err)
		require.Len(t, parsed.Promises, 1)
		assert.Equal(t, "Send the deck", parsed.Promises[0].Summary)
		require.NotNil(t, parsed.Promises[0].DueOn)
		assert.Equal(t, "2026-10-23", *parsed.Promises[0].DueOn)
		require.NotNil(t, parsed.Promises[0].DuePhrase)
		assert.Equal(t, "by 2026-10-23", *parsed.Promises[0].DuePhrase)
		assert.Equal(t, "m10:owed_by", parsed.Promises[0].TargetKey)
	})

	t.Run("drops non-verbatim due_on while keeping verified due_phrase", func(t *testing.T) {
		quote := "I'll send the deck by Friday."
		parsed, err := peoplesweep.ParseCommitments(marshal(t, []map[string]any{{
			"source_id":  "m10",
			"quote":      quote,
			"start":      0,
			"end":        utf8.RuneCountInString(quote),
			"direction":  peoplesweep.CommitmentOwedBy,
			"summary":    "Send the deck",
			"due_on":     "2026-10-23",
			"due_phrase": "by Friday",
		}}), makeWindow(quote, 0, peoplesweep.CommitmentOwedBy))
		require.NoError(t, err)
		require.Len(t, parsed.Promises, 1)
		assert.Nil(t, parsed.Promises[0].DueOn)
		require.NotNil(t, parsed.Promises[0].DuePhrase)
		assert.Equal(t, "by Friday", *parsed.Promises[0].DuePhrase)
	})

	t.Run("rejects mismatched direction, unverified quote, and mask rune", func(t *testing.T) {
		w := makeWindow("I'll send it.", 0, peoplesweep.CommitmentOwedBy)
		_, err := peoplesweep.ParseCommitments(marshal(t, []map[string]any{{
			"source_id": "m10", "quote": "I'll send it.", "start": 0, "end": 13,
			"direction": peoplesweep.CommitmentOwedTo, "summary": "Send it", "due_on": nil, "due_phrase": nil,
		}}), w)
		require.Error(t, err)

		_, err = peoplesweep.ParseCommitments(marshal(t, []map[string]any{{
			"source_id": "m10", "quote": "I'll lend it.", "start": 0, "end": 13,
			"direction": peoplesweep.CommitmentOwedBy, "summary": "Send it", "due_on": nil, "due_phrase": nil,
		}}), w)
		require.Error(t, err)

		masked := "abc" + string(peoplesweep.CommitmentQuoteMask) + "def"
		_, err = peoplesweep.ParseCommitments(marshal(t, []map[string]any{{
			"source_id": "m10", "quote": masked, "start": 0, "end": 7,
			"direction": peoplesweep.CommitmentOwedBy, "summary": "Send it", "due_on": nil, "due_phrase": nil,
		}}), makeWindow(masked, 0, peoplesweep.CommitmentOwedBy))
		require.Error(t, err)
	})

	t.Run("deduplicates same message and direction across shifted quote spans", func(t *testing.T) {
		body := "I'll call you tomorrow."
		parsed, err := peoplesweep.ParseCommitments(marshal(t, []map[string]any{
			{"source_id": "m10", "quote": "I'll call you tomorrow.", "start": 0, "end": 23, "direction": peoplesweep.CommitmentOwedBy, "summary": "First", "due_on": nil, "due_phrase": nil},
			{"source_id": "m10", "quote": "I'll call you", "start": 0, "end": 13, "direction": peoplesweep.CommitmentOwedBy, "summary": "Second", "due_on": nil, "due_phrase": nil},
		}), makeWindow(body, 0, peoplesweep.CommitmentOwedBy))
		require.NoError(t, err)
		require.Len(t, parsed.Promises, 1)
		assert.Equal(t, "m10:owed_by", parsed.Promises[0].TargetKey)
	})
}

func TestCommitmentConfigValidate(t *testing.T) {
	t.Parallel()
	var cfg peoplesweep.Config
	cfg.ApplyDefaults()
	assert.NoError(t, cfg.Commitments.Validate(cfg.Budgets))

	cfg.Commitments.Enabled = true
	assert.NoError(t, cfg.Commitments.Validate(cfg.Budgets))

	cfg.Commitments.MaxBytes = 121 << 10
	assert.Error(t, cfg.Commitments.Validate(cfg.Budgets))
}
