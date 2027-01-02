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
	empty := ""
	detail := &generated.PersonMergeDetail{ReviewCandidates: []generated.PersonMergeReviewCandidate{
		{ID: 1, State: "pending", AbsorbedValue: &empty},
	}}
	require.NoError(t, writePersonMergeCandidates(&output, detail))
	assert.Regexp(t, `(?m)survivor +\(unavailable\)$`, output.String())
	assert.Regexp(t, `(?m)absorbed +""$`, output.String())
}

func TestWritePersonSplitResultListsUntouchedLinks(t *testing.T) {
	var output bytes.Buffer
	ownerLabel := "Carol"
	orgLabel := "Acme Corp"
	fieldLabel := "Manager"
	fieldSlug := "manager"
	targetLabel := "Alice"
	rowID := int64(42)
	result := &generated.PersonSplitResult{
		Split: generated.PersonSplit{
			ID: 9, MergeID: 3, SourcePersonID: 1, NewPersonID: 2,
			NewPersonUID: "uid-2", SourceRevisionBefore: 4, SourceRevisionAfter: 5,
			ExactReversal: false,
		},
		SourcePerson:        generated.Person{ID: 1, VcardUID: "uid-1"},
		NewPerson:           generated.Person{ID: 2, VcardUID: "uid-2"},
		ExactReversal:       false,
		UIDAliasDisposition: "retired_uid_alias_retargeted",
		AmbiguousRows:       []generated.PersonMergeRowRef{},
		UnrestoredRows: []generated.PersonMergeRowRef{
			{
				TableName:      "person_attribute_values",
				OriginalRowID:  &rowID,
				OriginalRowKey: "42",
				Action:         "deduplicated",
				Link: &generated.PersonSplitLinkRef{
					OwnerKind:      generated.PersonSplitLinkRefOwnerKindPerson,
					OwnerID:        3,
					OwnerLabel:     &ownerLabel,
					FieldSlug:      &fieldSlug,
					FieldLabel:     &fieldLabel,
					TargetPersonID: 1,
					TargetLabel:    &targetLabel,
					Active:         false,
				},
			},
			{
				TableName:      "organization_attribute_values",
				OriginalRowKey: "43",
				Action:         "repointed",
				Link: &generated.PersonSplitLinkRef{
					OwnerKind:      generated.PersonSplitLinkRefOwnerKindOrganization,
					OwnerID:        8,
					OwnerLabel:     &orgLabel,
					FieldSlug:      &fieldSlug,
					TargetPersonID: 1,
					Active:         true,
				},
			},
		},
		IdentityRevision: 7,
		CacheState:       generated.PersonSplitResultCacheStateReady,
	}
	require.NoError(t, writePersonSplitResult(&output, result))
	text := output.String()
	assert.Contains(t, text, "Exact reversal: false\n")
	assert.Contains(t, text, "Unrestored rows: 2\n")
	assert.Contains(t, text, "  Left as is: Carol (person #3) — Manager -> Alice (person #1) (inactive)\n")
	assert.Contains(t, text, "  Left as is: Acme Corp (organization #8) — manager -> person #1 (active)\n")
}
