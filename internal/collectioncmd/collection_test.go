package collectioncmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func TestCollectionListAlignsWideNames(t *testing.T) {
	var out bytes.Buffer
	renderCollectionList(&out, []daemonclient.CLICollection{
		{Name: "仕事のメール", SourceIDs: []int64{1, 2}, MessageCount: 12},
		{Name: "Family", SourceIDs: []int64{3}, MessageCount: 3},
	})

	assert.Equal(t, "NAME          SOURCES  MESSAGES\n"+
		"仕事のメール  2        12\n"+
		"Family        1        3\n", out.String())
}
