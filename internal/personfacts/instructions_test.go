package personfacts

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

func TestNormalizeInstructionText(t *testing.T) {
	for _, text := range []string{"Call me  VEE.", "call me vee", "  ＣＡＬＬ\tme Vee!? "} {
		assert.Equal(t, "call me vee", NormalizeInstructionText(text))
	}
	assert.Equal(t, "strasse", NormalizeInstructionText("Straße."))
}

func TestInstructionKeyShapeAndScope(t *testing.T) {
	assert := assert.New(t)
	key := InstructionKey(InstructionKindAddressAs, "", "Vee", "Call me Vee.")
	assert.Regexp(`^[0-9a-f]{64}$`, key)
	assert.Equal(key, InstructionKey(InstructionKindAddressAs, "", "VEE", "call me vee"))
	assert.NotEqual(key, InstructionKey(InstructionKindAddressAs, "email:alice@example.com", "Vee", "call me vee"))
	assert.NotEqual(key, InstructionKey(InstructionKindAddressAs, "", "Val", "call me vee"))
	assert.True(SingleValuedInstructionKind(InstructionKindAddressAs))
	assert.True(SingleValuedInstructionKind(InstructionKindPreferChannel))
	assert.False(SingleValuedInstructionKind(InstructionKindTopic))
}

func TestValidateInstructionText(t *testing.T) {
	now := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		in     InstructionText
		reason string
	}{
		{"unknown", InstructionText{Kind: "fax", Text: "hello"}, "unknown-kind"},
		{"long", InstructionText{Kind: InstructionKindOther, Text: strings.Repeat("界", 281)}, "text-length"},
		{"case-fold expansion", InstructionText{Kind: InstructionKindOther, Text: strings.Repeat("ß", 141)}, "text-length"},
		{"empty", InstructionText{Kind: InstructionKindOther}, "text-length"},
		{"semicolon", InstructionText{Kind: InstructionKindOther, Text: "use bullets; be brief"}, "multiple-statements"},
		{"newline", InstructionText{Kind: InstructionKindOther, Text: "be brief\nuse bullets"}, "multiple-statements"},
		{"example", InstructionText{Kind: InstructionKindOther, Text: "use e.g. bullets"}, ""},
		{"value required", InstructionText{Kind: InstructionKindAddressAs, Text: "call me Vee"}, "value-required"},
		{"value long", InstructionText{Kind: InstructionKindAddressAs, Text: "call me Vee", ValueText: strings.Repeat("界", 65)}, "value-length"},
		{"channel", InstructionText{Kind: InstructionKindPreferChannel, Text: "prefer fax", ValueText: "fax"}, "unknown-channel"},
		{"scope", InstructionText{Kind: InstructionKindAvoidAddress, Text: "avoid work email"}, "scope-required"},
		{"order", InstructionText{Kind: InstructionKindTiming, Text: "no calls before 9am", ValidFrom: now, ValidUntil: &now}, "validity-order"},
		{"too far", InstructionText{Kind: InstructionKindTiming, Text: "no calls before 9am", ValidFrom: now, ValidUntil: new(now.Add(184 * 24 * time.Hour))}, "valid-until-too-far"},
		{"nul text", InstructionText{Kind: InstructionKindOther, Text: "a\x00b"}, "nul-character"},
		{"nul value", InstructionText{Kind: InstructionKindOther, Text: "c", ValueText: "a\x00b"}, "nul-character"},
		{"address as", InstructionText{Kind: InstructionKindAddressAs, Text: "call me Vee", ValueText: "Vee"}, ""},
		{"prefer channel", InstructionText{Kind: InstructionKindPreferChannel, Text: "text me", ValueText: "sms"}, ""},
		{"avoid channel", InstructionText{Kind: InstructionKindAvoidChannel, Text: "no phone calls", ValueText: "phone"}, ""},
		{"avoid address", InstructionText{Kind: InstructionKindAvoidAddress, Text: "avoid alice@example.com", ScopeKey: "email:alice@example.com", ScopeAddress: "alice@example.com"}, ""},
		{"timing", InstructionText{Kind: InstructionKindTiming, Text: "no calls before 9am", ValidFrom: now, ValidUntil: new(now.Add(183 * 24 * time.Hour))}, ""},
		{"format", InstructionText{Kind: InstructionKindFormat, Text: "use bullets"}, ""},
		{"topic", InstructionText{Kind: InstructionKindTopic, Text: "avoid discussing work"}, ""},
		{"other", InstructionText{Kind: InstructionKindOther, Text: "keep it brief"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			err := ValidateInstructionText(tt.in)
			if tt.reason == "" {
				assert.Nil(err)
				return
			}
			require.NotNil(err)
			assert.Equal(tt.reason, err.Reason)
		})
	}
}

func TestInstructionValidationNormalizesBeforeLength(t *testing.T) {
	failure := ValidateInstructionText(InstructionText{Kind: InstructionKindOther, Text: strings.Repeat("ﬃ", 100)})
	require.NotNil(t, failure)
	assert.Equal(t, "text-length", failure.Reason)
}

func TestInstructionNormalizationIdentityProperty(t *testing.T) {
	for _, text := range []string{"_Ꮡ𒑒", "a! !"} {
		normalized := NormalizeInstructionText(text)
		assert.Equal(t, normalized, NormalizeInstructionText(normalized))
	}
	rapid.Check(t, func(rt *rapid.T) {
		text := rapid.String().Draw(rt, "text")
		normalized := NormalizeInstructionText(text)
		assert.Equal(rt, normalized, NormalizeInstructionText(normalized))
		assert.Equal(rt, InstructionKey(InstructionKindTopic, "", "", text), InstructionKey(InstructionKindTopic, "", "", normalized))
	})
}
func TestOwnerInstructionTransitions(t *testing.T) {
	active := InstructionState{Status: InstructionStatusActive, ReviewState: InstructionReviewNone, Origin: InstructionOriginOwner}
	unsure, err := NextInstructionState(active, InstructionActionUnsure, true)
	require.NoError(t, err)
	assert.Equal(t, InstructionStatusActive, unsure.Status)
	assert.Equal(t, InstructionReviewUnsure, unsure.ReviewState)
	confirmed, err := NextInstructionState(unsure, InstructionActionConfirm, true)
	require.NoError(t, err)
	assert.Equal(t, InstructionReviewNone, confirmed.ReviewState)
	for _, action := range []InstructionAction{InstructionActionReject, InstructionActionRevoke} {
		terminal, err := NextInstructionState(active, action, true)
		require.NoError(t, err)
		_, err = NextInstructionState(terminal, InstructionActionConfirm, true)
		require.ErrorIs(t, err, ErrInstructionTransition)
	}
	_, err = NextInstructionState(active, InstructionActionConfirm, false)
	require.ErrorIs(t, err, ErrInstructionTransition)
}
