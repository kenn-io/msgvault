package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBatchPersistPGClearEditedEligibility(t *testing.T) {
	batch := []*MessagePersistData{
		{Message: &Message{SourceID: 1, SourceMessageID: "one", MessageType: "slack"}, PreserveLabels: true},
		{Message: &Message{SourceID: 1, SourceMessageID: "two", MessageType: "slack"}, PreserveLabels: true},
	}
	assert.True(t, canBatchPersistMessagesPG(batch))
	batch[1].ClearEdited = true
	assert.False(t, canBatchPersistMessagesPG(batch))
}
