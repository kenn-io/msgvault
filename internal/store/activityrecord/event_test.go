package activityrecord

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestActivityValueValidationRejectsUnknownValues(t *testing.T) {
	assert := assert.New(t)
	assert.True(DirectionInbound.Valid())
	assert.True(ChannelMeeting.Valid())
	assert.True(RoleAttendee.Valid())
	assert.True(EvidenceDirect.Valid())
	assert.True(RefKindMessage.Valid())

	assert.False(Direction("sideways").Valid())
	assert.False(Channel("fax").Valid())
	assert.False(Role("spectator").Valid())
	assert.False(Evidence("hearsay").Valid())
	assert.False(RefKind("note").Valid())
}
