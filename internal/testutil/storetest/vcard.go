package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vcard"
)

func FindProperty(
	t *testing.T, properties []vcard.PropertyOccurrence, name string,
) vcard.PropertyOccurrence {
	t.Helper()
	for _, property := range properties {
		if property.Property.Name == name {
			return property
		}
	}
	require.FailNow(t, "property not found", name)
	return vcard.PropertyOccurrence{}
}

func ParseEnvelope(
	t *testing.T, raw []byte, sourceRef, sourceUID string,
) vcard.ResourceEnvelope {
	t.Helper()
	envelope, err := vcard.ParseResourceEnvelope(raw)
	require.NoError(t, err)
	envelope.SourceRef = sourceRef
	envelope.SourceResourceUID = sourceUID
	return envelope
}

func ReplaceFormattedName(
	t *testing.T,
	envelope vcard.ResourceEnvelope,
	value string,
) vcard.ResourceEnvelope {
	t.Helper()
	current := FindProperty(t, envelope.PropertyTree, "FN")
	replacement, err := vcard.NewProperty(
		current.Property.Group, current.Property.OriginalName, value,
	)
	require.NoError(t, err)
	merged, err := envelope.MergeProperties([]vcard.PropertyEdit{{
		Identity: current.Identity, Property: replacement,
	}})
	require.NoError(t, err)
	prepared, err := merged.PrepareCanonicalRender()
	require.NoError(t, err)
	return prepared
}
