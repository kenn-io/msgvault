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
	for _, tc := range []struct {
		name, from, to string
		reply          bool
		file           string
	}{
		{"incoming", alex.Address, storetest.OwnerAddress, false, ""},
		{"outgoing", storetest.OwnerAddress, alex.Address, false, ""},
		{"incoming with acknowledgement", alex.Address, storetest.OwnerAddress, true, ""},
		{"outgoing with acknowledgement", storetest.OwnerAddress, alex.Address, true, ""},
		{"incoming with file", alex.Address, storetest.OwnerAddress, false, "report.txt"},
		{"outgoing with file", storetest.OwnerAddress, alex.Address, false, "report.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				id := f.PersistEmail(storetest.EmailSpec{Thread: strconv.Itoa(mask), From: tc.from, FileName: tc.file, To: []string{tc.to}, Body: "Update.", SentAt: now.Add(-72 * time.Hour)})
				facts[id] = e
				if tc.reply {
					reply := f.PersistEmail(storetest.EmailSpec{Thread: strconv.Itoa(mask), From: tc.to, To: []string{tc.from}, Body: "Thanks.", SentAt: now.Add(-71 * time.Hour)})
					facts[reply] = store.LoopMessageEvidence{Acknowledgement: true}
				}
			}

			q := store.LoopQuery{EvidenceVersion: evidenceVersion}
			reader := &storeReader{ctx: ctx, st: f.Store}
			required := map[int64]store.LoopMessageEvidence{}
			for conv, err := range f.Store.LoopConversationsContext(ctx, q) {
				require.NoError(t, err)
				for _, m := range conv.Messages {
					id := m.ID
					_, token, hit, err := f.Store.LoopMessageEvidenceContext(ctx, id, evidenceVersion)
					require.NoError(t, err)
					require.False(t, hit)
					require.NoError(t, f.Store.SaveLoopMessageEvidenceContext(ctx, id, evidenceVersion, token, facts[id]))
				}
				d, err := Detect(conv, reader.in(conv))
				require.NoError(t, err)
				if len(d.Loops) > 0 || d.Unparsed > 0 {
					required[conv.ConversationID] = facts[conv.Messages[len(conv.Messages)-1].ID]
				}
			}
			require.NotEmpty(t, required)
			for conv, err := range f.Store.LoopConversationsContext(ctx, q) {
				require.NoError(t, err)
				delete(required, conv.ConversationID)
			}
			for _, evidence := range required {
				assert.Failf(t, "filter hid a detection", "facts: %+v", evidence)
			}
		})
	}
}
