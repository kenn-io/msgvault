package textimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizePhone(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		// Valid E.164
		{"+15551234567", "+15551234567", false},
		// Strip formatting
		{"+1 (555) 123-4567", "+15551234567", false},
		{"+1-555-123-4567", "+15551234567", false},
		{"1-555-123-4567", "+15551234567", false},
		// International
		{"+447700900000", "+447700900000", false},
		{"+44 7700 900000", "+447700900000", false},
		// No country code — assume US
		{"5551234567", "+15551234567", false},
		{"(555) 123-4567", "+15551234567", false},
		// Email — not a phone
		{"alice@icloud.com", "", true},
		// Short code
		{"12345", "", true},
		// Empty
		{"", "", true},
		// System identifier
		{"status@broadcast", "", true},
		// International 00-prefix
		{"0033624921221", "+33624921221", false},
		// Leading whitespace
		{" +15551234567", "+15551234567", false},
		{"\t+44 7700 900000", "+447700900000", false},
		// 00-prefix too short after conversion
		{"0012345", "", true},
		// Trunk prefix (0)
		{"+44 (0)7700 900000", "+447700900000", false},
		// Embedded + (invalid)
		{"1+5551234567", "", true},
		// Sender names that contain a number
		{"X5551234567", "", true},
		{"+15551234567x", "", true},
		{"Bank 555 123 4567", "", true},
		{"urn:biz:5551234567", "", true},
		// Digits of other scripts have no place in E.164
		{"+\u0661\u0665\u0665\u0665\u0661\u0662\u0663", "", true},
		// Leading-zero national numbers without a country code
		{"020 7946 0958", "", true},
		{"07700900123", "", true},
		{"0412 345 678", "", true},
		{"030 123456", "", true},
		{"(0)20 7946 0958", "", true},
		// Explicit +0 / 000 are invalid E.164 country codes
		{"+02079460958", "", true},
		{"000447700900123", "", true},
		// Too long (>15 digits)
		{"+1234567890123456", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := NormalizePhone(tt.input)
			if tt.wantErr {
				assert.Error(t, err, "NormalizePhone(%q) = %q, want error", tt.input, got)
				return
			}
			require.NoError(t, err, "NormalizePhone(%q)", tt.input)
			assert.Equal(t, tt.want, got, "NormalizePhone(%q)", tt.input)
			assert.True(t, IsE164(got), "NormalizePhone(%q) = %q is not valid E.164", tt.input, got)
		})
	}
}

func TestCallingCodeTableIsPrefixFree(t *testing.T) {
	for a := range validCallingCodes {
		for b := range validCallingCodes {
			if a != b && len(a) < len(b) {
				assert.NotEqual(t, a, b[:len(a)], "calling code %q is a prefix of %q", a, b)
			}
		}
	}
}

func TestCallingCodeFromE164(t *testing.T) {
	tests := []struct {
		phone string
		want  string
	}{
		{"+15551234567", "1"},
		{"+447700900123", "44"},
		{"+4930123456", "49"},
		{"+61412345678", "61"},
		{"+390212345678", "39"},
		{"+353871234567", "353"},
		{"+85291234567", "852"},
		{"020 7946 0958", ""},
		{"not-a-phone", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, CallingCodeFromE164(tt.phone), "CallingCodeFromE164(%q)", tt.phone)
	}
}

func TestNormalizePhoneWithCallingCode(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		callingCode string
		want        string
		wantErr     bool
	}{
		{"UK mobile", "07700900123", "44", "+447700900123", false},
		{"UK landline", "020 7946 0958", "44", "+442079460958", false},
		{"AU 10-digit leading zero", "0412 345 678", "61", "+61412345678", false},
		{"DE landline", "030 123456", "49", "+4930123456", false},
		{"IT keeps leading zero", "02 1234 5678", "39", "+390212345678", false},
		{"HU 06 mobile trunk prefix", "06 20 123 4567", "36", "+36201234567", false},
		{"HU 06 landline trunk prefix", "06 1 234 5678", "36", "+3612345678", false},
		{"HU rejects single-zero trunk", "020 123 4567", "36", "", true},
		{"HU rejects short 06 number", "061234", "36", "", true},
		{"ES closed plan rejects leading zero", "0912345678", "34", "", true},
		{"DK closed plan rejects leading zero", "012345678", "45", "", true},
		{"SG closed plan rejects leading zero", "091234567", "65", "", true},
		{"explicit plus overrides calling code", "+15551234567", "44", "+15551234567", false},
		{"00 prefix overrides calling code", "004930123456", "44", "+4930123456", false},
		{"non-zero international number kept", "15551234567", "44", "+15551234567", false},
		{"NANP rejects leading zero", "020 7946 0958", "1", "", true},
		{"short code rejected", "01234", "44", "", true},
		{"empty calling code rejects leading zero", "07700900123", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizePhoneWithCallingCode(tt.raw, tt.callingCode)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.True(t, IsE164(got))
		})
	}
}

func TestNormalizePhoneForCountry(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		country string
		want    string
		wantErr bool
	}{
		{"UK leading zero", "07700900123", "gb", "+447700900123", false},
		{"UK bare national", "7700900123", "gb", "+447700900123", false},
		{"UK already country coded", "447700900123", "gb", "+447700900123", false},
		{"UK already country coded 9-digit NSN", "44123456789", "gb", "+44123456789", false},
		{"UK explicit E.164", "+447700900123", "gb", "+447700900123", false},
		{"BR bare national starting with 55", "55999991234", "br", "+5555999991234", false},
		{"BR bare landline starting with 55", "5512345678", "br", "+555512345678", false},
		{"BR already country coded", "5555999991234", "br", "+5555999991234", false},
		{"BR leading zero", "011999991234", "br", "+5511999991234", false},
		{"IN bare national starting with 91", "9123456789", "in", "+919123456789", false},
		{"IN already country coded", "919123456789", "in", "+919123456789", false},
		{"IN leading zero", "09123456789", "in", "+919123456789", false},
		{"HU 06 domestic mobile", "06201234567", "hu", "+36201234567", false},
		{"HU bare national mobile", "201234567", "hu", "+36201234567", false},
		{"HU bare national starting with 36", "36123456", "hu", "+3636123456", false},
		{"HU already country coded", "36201234567", "hu", "+36201234567", false},
		{"HU rejects single-zero trunk", "0201234567", "hu", "", true},
		{"foreign E.164 keeps own code", "+15551234567", "gb", "+15551234567", false},
		{"US bare 10-digit", "5551234567", "us", "+15551234567", false},
		{"US already country coded", "15551234567", "us", "+15551234567", false},
		{"IT keeps leading zero", "02 1234 5678", "IT", "+390212345678", false},
		{"IT bare mobile starting with 39", "3912345678", "IT", "+393912345678", false},
		{"IT already country coded mobile", "393912345678", "IT", "+393912345678", false},
		{"short code stays rejected", "12345", "gb", "", true},
		{"unknown country falls back", "07700900123", "zz", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizePhoneForCountry(tt.raw, tt.country)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.True(t, IsE164(got))
		})
	}
}
