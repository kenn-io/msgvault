package profilecmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestPersonMergeShowUnavailableValue(t *testing.T) {
	var output bytes.Buffer
	cmd := testRuntime("").MergeShow()
	cmd.SetOut(&output)
	empty := ""
	detail := &generated.PersonMergeDetail{ReviewCandidates: []generated.PersonMergeReviewCandidate{
		{ID: 1, State: "pending", AbsorbedValue: &empty},
	}}
	require.NoError(t, writePersonMergeCandidates(cmd, detail))
	assert.Regexp(t, `(?m)survivor +\(unavailable\)$`, output.String())
	assert.Regexp(t, `(?m)absorbed +""$`, output.String())
}
