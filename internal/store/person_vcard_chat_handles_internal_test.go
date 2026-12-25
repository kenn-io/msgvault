package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vcard"
)

func TestChatHandleSQLitePlan(t *testing.T) {
	st := openTestStore(t)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	plan := explainPlan(t, st, personVCardChatHandlesSQL(false), 1)
	require.Contains(t, plan, "SEARCH p ", plan)
	assert.Greater(t, strings.Index(plan, "SEARCH o "), strings.Index(plan, "SEARCH p "), plan)
	assert.Contains(t, plan, "participant_id=?", plan)
}

func TestChatHandleAppleEncoding(t *testing.T) {
	h := PersonVCardChatHandle{Service: "discord", Value: "alice#1234"}
	profile, _ := h.VCardProjection(vcard.Version30)
	assert.Equal(t, "x-apple:alice%231234", profile.Value)
	assert.Equal(t, &h.Value, profile.XUser)
}

func TestChatHandleEmailUsername(t *testing.T) {
	assert.False(t, publicChatHandle(ContactAddressUsername, "alice@example.test"))
	assert.True(t, publicChatHandle(ContactAddressUsername, "@alice"))
}
