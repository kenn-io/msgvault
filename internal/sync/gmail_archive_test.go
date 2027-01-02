package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewVerification(t *testing.T) {
	integrityOK := true
	tests := []struct {
		name       string
		found      bool
		integrity  *bool
		gmailTotal int64
		archived   int64
		withRaw    int64
		wantDiff   int64
		wantPct    float64
	}{
		{
			name:       "missing from archive",
			found:      true,
			integrity:  &integrityOK,
			gmailTotal: 102415,
			archived:   8508,
			withRaw:    8508,
			wantDiff:   93907,
			wantPct:    100,
		},
		{
			name:       "empty archive avoids divide by zero",
			found:      true,
			integrity:  &integrityOK,
			gmailTotal: 500,
			archived:   0,
			withRaw:    0,
			wantDiff:   500,
			wantPct:    0,
		},
		{
			name:       "extra in archive is negative",
			found:      true,
			integrity:  &integrityOK,
			gmailTotal: 100,
			archived:   120,
			withRaw:    120,
			wantDiff:   -20,
			wantPct:    100,
		},
		{
			name:       "partial raw coverage",
			found:      true,
			integrity:  nil,
			gmailTotal: 10,
			archived:   10,
			withRaw:    5,
			wantDiff:   0,
			wantPct:    50,
		},
		{
			name:       "account not found in archive",
			found:      false,
			integrity:  &integrityOK,
			gmailTotal: 25,
			archived:   0,
			withRaw:    0,
			wantDiff:   25,
			wantPct:    0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			got := newVerification(
				"user@example.com",
				tc.found,
				tc.integrity,
				tc.gmailTotal,
				tc.archived,
				tc.withRaw,
			)
			assert.Equal("user@example.com", got.Email)
			assert.Equal(tc.found, got.ArchiveAccountFound)
			assert.Equal(tc.integrity != nil, got.DatabaseIntegrityChecked)
			assert.Equal(tc.integrity, got.DatabaseIntegrityOK)
			assert.Equal(tc.gmailTotal, got.GmailMessagesTotal)
			assert.Equal(tc.archived, got.ArchivedMessages)
			assert.Equal(tc.withRaw, got.RawMIMEMessages)
			assert.Equal(tc.wantDiff, got.Difference)
			assert.InDelta(tc.wantPct, got.RawMIMECoveragePct, 0.0001)
		})
	}
}
