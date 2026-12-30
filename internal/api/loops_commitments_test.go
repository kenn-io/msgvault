package api_test

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLoopsCommitmentsAPIAndDecisions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	l := newLoopFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	save := func(body string, ago time.Duration, due string) string {
		id := l.f.PersistEmail(storetest.EmailSpec{
			Thread: body, From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-ago),
		})
		require.NoError(l.f.Store.SaveCommitmentReads(t.Context(), []peoplesweep.CommitmentRead{{
			MessageID: id, BodySHA256: store.CommitmentBodyHash(body),
			Promises: []peoplesweep.CommitmentPromise{{Summary: "Send it", Quote: body, End: int64(len(body)), DueOn: &due}},
		}}))
		return fmt.Sprintf("c%d", id)
	}
	save("I'll send the notes.", 48*time.Hour, now.AddDate(0, 0, 7).Format(time.DateOnly))
	late := save("I'll send the contract.", 24*time.Hour, now.AddDate(0, 0, -2).Format(time.DateOnly))

	paged := l.list(t, "?limit=1")
	assert.True(paged.CommitmentsTruncated)
	require.NotEmpty(paged.NextCursor)
	require.Len(paged.Commitments, 1)
	next := l.list(t, "?limit=1&cursor="+url.QueryEscape(paged.NextCursor))
	assert.Len(next.Items, 1)
	assert.Empty(next.Commitments, "only the first page has promises")
	c := paged.Commitments[0]
	assert.Equal(late, c.ID, "overdue comes first")
	assert.Equal(fmt.Sprintf("c%d", c.MessageID), c.ID)
	assert.True(c.Overdue)
	assert.Equal("owed_by", c.Direction)
	assert.Equal("alex@example.test", c.Counterparty.Address)
	require.Len(c.Promises, 1)
	assert.Equal("I'll send the contract.", c.Promises[0].Quote)

	decide := func(id, body string) (int, string) {
		w := l.do(t, http.MethodPost, "/api/v1/loops/commitments/"+id+"/decision", body)
		return w.Code, w.Body.String()
	}
	code, body := decide(late, `{"state":"done"}`)
	require.Equal(http.StatusOK, code, body)
	assert.Contains(body, `"state":"done"`)
	assert.Len(l.list(t, "").Commitments, 1)
	code, _ = decide(late, `{"state":"open"}`)
	require.Equal(http.StatusOK, code)
	assert.Len(l.list(t, "").Commitments, 2)
	code, _ = decide(late, fmt.Sprintf(`{"state":"snoozed","until":%q}`, now.Add(-time.Hour).Format(time.RFC3339)))
	assert.Equal(http.StatusBadRequest, code)
	code, _ = decide("12", `{"state":"done"}`)
	assert.Equal(http.StatusBadRequest, code)
	code, _ = decide("c999999", `{"state":"done"}`)
	assert.Equal(http.StatusNotFound, code)
}
