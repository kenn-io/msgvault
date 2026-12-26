package store

import (
	"errors"
	"math"
	"testing"
)

func TestNormalizeContactFrequencyRange(t *testing.T) {
	def := AttributeDefinition{
		UniversalID: AttributeUniversalIDContactFrequency,
		Slug:        AttributeSlugContactFrequency,
		ValueType:   AttributeValueInteger,
	}

	for _, bad := range []int64{-5, 0, 3661, math.MaxInt64} {
		v := bad
		_, err := normalizeAttributeValue(def, AttributeValue{Type: AttributeValueInteger, Integer: &v})
		if !errors.Is(err, ErrAttributeValueInvalid) {
			t.Errorf("contact_frequency=%d: got err=%v, want ErrAttributeValueInvalid", bad, err)
		}
	}

	for _, okVal := range []int64{1, 30, 3660} {
		v := okVal
		got, err := normalizeAttributeValue(def, AttributeValue{Type: AttributeValueInteger, Integer: &v})
		if err != nil {
			t.Errorf("contact_frequency=%d: unexpected err=%v", okVal, err)
			continue
		}
		if got.Integer == nil || *got.Integer != okVal {
			t.Errorf("contact_frequency=%d: got %v", okVal, got.Integer)
		}
	}

	// Other integer attributes remain unbounded.
	otherDef := AttributeDefinition{
		UniversalID: "other-integer",
		Slug:        "other_integer",
		ValueType:   AttributeValueInteger,
	}
	neg := int64(-5)
	if _, err := normalizeAttributeValue(otherDef, AttributeValue{Type: AttributeValueInteger, Integer: &neg}); err != nil {
		t.Errorf("other integer attribute should accept -5, got %v", err)
	}
}
