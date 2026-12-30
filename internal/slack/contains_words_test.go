package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestContainsWords(t *testing.T) {
	for _, tc := range []struct {
		text, phrase string
		want         bool
	}{
		{"Outage (Severity: 1).", "Severity: 1", true},
		{"range [1, 5)", "[1, 5]", false},
		{"([payments])", "payments", true},
		{"x(payments)", "payments", false},
		{"prepayments payments", "payments", true},
		{"(prepayments (payments", "payments", true},
		{"((((x", "(", false},
		{"(((( x", "(", true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			assert.Equal(t, tc.want, containsWords(tc.text, tc.phrase))
		})
	}
}
