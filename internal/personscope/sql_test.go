package personscope_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestEmptyPersonPopulationProducesFalsePredicate(t *testing.T) {
	scope := personscope.Scope{Directions: []personscope.Direction{personscope.FromPerson}}
	require.NoError(t, personscope.Validate(scope))

	predicate, args := personscope.MessagePredicate(scope, "m", "c")

	assert.Equal(t, "FALSE", predicate)
	assert.Empty(t, args)
}

func TestPersonPredicateRejectsMissingDirectionsWithoutInvalidSQL(t *testing.T) {
	scope := personscope.Scope{ParticipantIDs: []int64{4}}
	require.Error(t, personscope.Validate(scope))

	predicate, args := personscope.MessagePredicate(scope, "m", "c")

	assert.Equal(t, "FALSE", predicate)
	assert.Empty(t, args)
}

func TestDomainPredicateMembership(t *testing.T) {
	f := storetest.New(t)
	sender := f.EnsureParticipant("author@example.com", "Author", "example.com")
	recipient := f.EnsureParticipant("reader@example.net", "Reader", "example.net")
	member := f.EnsureParticipant("member@example.org", "Member", "example.org")
	id := f.CreateMessage("relay")
	exec := func(statement string, args ...any) {
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(statement), args...)
		require.NoError(t, err)
	}
	exec("UPDATE messages SET sender_id=? WHERE id=?", sender, id)
	exec("INSERT INTO conversation_participants (conversation_id,participant_id) VALUES (?,?)", f.ConvID, member)
	require.NoError(t, f.Store.ReplaceMessageRecipients(id, "to", []int64{recipient}, nil))
	matches := func(domain string) bool {
		condition, args := personscope.DomainPredicate([]string{domain}, "m")
		var found bool
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind("SELECT EXISTS (SELECT 1 FROM messages m WHERE "+condition+")"), args...).Scan(&found))
		return found
	}
	assert.True(t, matches("EXAMPLE.COM"))
	assert.True(t, matches("example.net"))
	assert.True(t, matches("example.org"))
	exec("INSERT INTO message_recipients (message_id,participant_id,recipient_type,is_relayed,email_address) VALUES (?,?,'from',TRUE,'list@relay.example')", id, sender)
	assert.True(t, matches("relay.example"))
	assert.False(t, matches("example.com"))
}
