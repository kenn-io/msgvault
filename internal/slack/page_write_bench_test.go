package slack

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func openBenchStore(b *testing.B) *store.Store {
	b.Helper()
	dsn := os.Getenv("MSGVAULT_TEST_DB")
	var (
		st  *store.Store
		err error
	)
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		st, err = store.OpenContext(b.Context(), dsn)
	} else {
		st, err = store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "bench.db"))
	}
	require.NoError(b, err)
	b.Cleanup(func() { _ = st.Close() })
	require.NoError(b, st.InitSchemaContext(b.Context()))
	return st
}

func BenchmarkProcessPage(b *testing.B) {
	runID := time.Now().UnixNano()
	for _, mode := range []string{"insert", "overlap"} {
		for _, pageSize := range []int{10, 50, 100, 200} {
			b.Run(fmt.Sprintf("%s/msgs=%d", mode, pageSize), func(b *testing.B) {
				st := openBenchStore(b)
				source, err := st.GetOrCreateSource("slack", fmt.Sprintf("T01:UME:%s:%d:%d", mode, runID, pageSize))
				require.NoError(b, err)
				if st.IsPostgreSQL() {
					b.Cleanup(func() { _ = testutil.RemoveSource(st, source.ID) })
				}
				conv, err := st.EnsureConversation(b.Context(), source.ID, fmt.Sprintf("C%03d", pageSize), "general")
				require.NoError(b, err)
				imp := NewImporter(st, nil, "T01")
				for u := range 10 {
					uid := fmt.Sprintf("U%02d", u)
					imp.res.users[uid] = User{
						ID: uid,
						Profile: UserProfile{
							Email:       fmt.Sprintf("user%02d@example.com", u),
							DisplayName: fmt.Sprintf("User %02d", u),
						},
					}
					_, err := imp.res.resolveID(b.Context(), uid, conv)
					require.NoError(b, err)
				}
				cc := &convScope{
					sourceID:     source.ID,
					convID:       conv,
					channelID:    fmt.Sprintf("C%03d", pageSize),
					toRecipients: []messageRecipient{},
					opts:         ImportOptions{NoMedia: true},
				}
				makeMsgs := func(iter int) []Message {
					msgs := make([]Message, pageSize)
					base := 1700000000 + iter*10000
					for i := range pageSize {
						tsStr := fmt.Sprintf("%d.%06d", base+i, i)
						msgs[i] = Message{
							Type: "message",
							TS:   tsStr,
							User: fmt.Sprintf("U%02d", i%10),
							Text: fmt.Sprintf("Slack benchmark message %d in iteration %d", i, iter),
							Raw:  []byte(fmt.Sprintf(`{"type":"message","ts":%q,"user":"U%02d","text":"hello"}`, tsStr, i%10)),
						}
					}
					return msgs
				}
				var overlapMsgs []Message
				if mode == "overlap" {
					overlapMsgs = makeMsgs(0)
					require.NoError(b, imp.processPage(b.Context(), cc, overlapMsgs, &ImportSummary{}))
				}
				b.ResetTimer()
				for iter := range b.N {
					msgs := overlapMsgs
					if mode == "insert" {
						msgs = makeMsgs(iter)
					}
					require.NoError(b, imp.processPage(b.Context(), cc, msgs, &ImportSummary{}))
				}
			})
		}
	}
}
