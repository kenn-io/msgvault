package loops

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestListProgressesPastNewerEvidence(t *testing.T) {
	// serial: changes the package global listEvidenceBudget.
	assert := assert.New(t)
	require := require.New(t)
	SetListEvidenceBudgetForTest(t, 2)
	f := storetest.New(t)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	var anchor int64
	for i, body := range []string{"Hello there.", "Thanks for the note.", "Can you send the contract?"} {
		id := f.PersistEmail(storetest.EmailSpec{
			Thread: "newer-evidence", From: "alex@example.test", To: []string{storetest.OwnerAddress},
			Body: body, SentAt: now.Add(-5*24*time.Hour + time.Duration(i)*time.Minute),
		})
		anchor = id
		_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), id, evidenceVersion+1)
		require.NoError(err)
		require.False(hit)
		require.NotEmpty(token)
		require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), id, evidenceVersion+1, token, store.LoopMessageEvidence{Empty: true}))
	}

	first, err := List(t.Context(), f.Store, Options{}, now)
	require.NoError(err)
	assert.True(first.CoverageIncomplete)
	assert.Empty(first.Loops)

	second, err := List(t.Context(), f.Store, Options{}, now)
	require.NoError(err)
	assert.False(second.CoverageIncomplete)
	require.Len(second.Loops, 1)
	assert.Equal(anchor, second.Loops[0].Anchor.ID)
}

func TestEmailFilterPreservesDetection(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	// Exercise every combination, including new flags added to the saved facts.
	facts := make(map[int64]store.LoopMessageEvidence)
	for mask := range 1 << reflect.TypeFor[store.LoopMessageEvidence]().NumField() {
		var e store.LoopMessageEvidence
		v := reflect.ValueOf(&e).Elem()
		for i := range v.NumField() {
			v.Field(i).SetBool(mask&(1<<i) != 0)
		}
		id := f.PersistEmail(storetest.EmailSpec{Thread: strconv.Itoa(mask), From: alex.Address, To: []string{storetest.OwnerAddress}, Body: "Update.", SentAt: now.Add(-72 * time.Hour)})
		facts[id] = e
	}

	q := store.LoopQuery{EvidenceVersion: evidenceVersion}
	reader := &storeReader{ctx: ctx, st: f.Store}
	required := map[int64]bool{}
	for conv, err := range f.Store.LoopConversationsContext(ctx, q) {
		require.NoError(t, err)
		id := conv.Messages[0].ID
		_, token, hit, err := f.Store.LoopMessageEvidenceContext(ctx, id, evidenceVersion)
		require.NoError(t, err)
		require.False(t, hit)
		require.NoError(t, f.Store.SaveLoopMessageEvidenceContext(ctx, id, evidenceVersion, token, facts[id]))
		d, err := Detect(conv, reader)
		require.NoError(t, err)
		if len(d.Loops) > 0 || d.Unparsed > 0 {
			required[id] = true
		}
	}
	require.NotEmpty(t, required)
	for conv, err := range f.Store.LoopConversationsContext(ctx, q) {
		require.NoError(t, err)
		delete(required, conv.Messages[0].ID)
	}
	for id := range required {
		assert.Failf(t, "filter hid a detection", "facts: %+v", facts[id])
	}
}
