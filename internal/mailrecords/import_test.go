package mailrecords

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/verification"
)

func TestImportedClaims(t *testing.T) {
	records := []ImportedRecord{
		{Type: "ParcelDelivery", Fields: map[string]string{
			"tracking_number": "001234", "carrier": "Example Express",
			"expected_arrival_before": "2026-12-19", "status": "in_transit",
		}},
		{Type: "Order", Fields: map[string]string{"amount": "123456789012345678.0123", "currency": "CAD"}},
		{Type: "Invoice", Fields: map[string]string{"payment_due_date": "2027-01-09"}},
		{Type: "FlightReservation", Fields: map[string]string{"flight_number": "ZZ100"}},
		{Type: "LodgingReservation", Fields: map[string]string{"starts_at": "2026-12-31T16:00:00-05:00"}},
		{Type: "EventReservation", Fields: map[string]string{"location": "Example Hall"}},
	}
	result := Extract(Input{Imported: records, HTML: `<script type="application/ld+json">{"@type":"https://schema.org/Order","orderNumber":"hidden"}</script>`, Origin: "sender"})
	require.Len(t, result.Records, len(records))
	assert.Equal(t, "shipment", result.Kind)
	assert.Equal(t, "import", result.KindSource)
	assert.Equal(t, "claimed_by_importer", result.KindTrust)
	assert.Equal(t, "import-v1", result.ExtractorVersion)
	parcel := result.Records[0]
	assert.Equal(t, "import", parcel.Source)
	assert.Equal(t, Field{Value: "001234", Origin: "importer", Trust: "untrusted_text"}, parcel.Fields["tracking_number"])
	assert.Equal(t, "typed", parcel.Fields["expected_arrival_before"].Trust)
	assert.Equal(t, "untrusted_text", parcel.Fields["status"].Trust)
	assert.Equal(t, jsontext.Value("123456789012345678.0123"), result.Records[1].Fields["amount"].Value)
	assert.Empty(t, ImportedFromMetadata(`{"provider_metadata":{"imported_records":[{"type":"Order","fields":{"order_number":"A"}}]}}`))
	assert.Empty(t, Extract(Input{Imported: ImportedFromMetadata(`{"imported_records":[{"type":"Invoice","fields":{"amount":"invalid"}}]}`)}).Records)
}

func TestWithholdsImported(t *testing.T) {
	assert.True(t, WithholdsImported(verification.Content{Subject: "Your sign-in code"}, []ImportedRecord{{Type: "Order", Fields: map[string]string{"order_number": "123456"}}}))
	assert.True(t, WithholdsImported(verification.Content{Title: "Imported update"}, []ImportedRecord{{Type: "Order", Fields: map[string]string{"merchant": "Your sign-in code", "order_number": "482910"}}}))
	assert.False(t, WithholdsImported(verification.Content{Subject: "Your order"}, []ImportedRecord{{Type: "Order", Fields: map[string]string{"order_number": "123456"}}}))
	assert.False(t, WithholdsImported(verification.Content{Title: "Hotel reservation"}, []ImportedRecord{{Type: "LodgingReservation", Fields: map[string]string{"hotel": "Grand Hotel", "confirmation_number": "987654"}}}))
}

func TestImportedClaimsRejectInvalidEvidence(t *testing.T) {
	good := ImportedRecord{Type: "Order", Fields: map[string]string{"order_number": "A"}}
	for name, bad := range map[string]ImportedRecord{
		"unsupported type": {Type: "private", Fields: good.Fields},
		"unknown field":    {Type: "Order", Fields: map[string]string{"private": "hidden"}},
		"empty fields":     {Type: "Order"},
		"invalid date":     {Type: "ParcelDelivery", Fields: map[string]string{"expected_arrival_after": "2026-02-29"}},
		"invalid decimal":  {Type: "Invoice", Fields: map[string]string{"amount": "1e5"}},
		"invalid currency": {Type: "Order", Fields: map[string]string{"currency": "private"}},
		"empty":            {Type: "Order", Fields: map[string]string{"merchant": " "}},
		"NUL":              {Type: "Order", Fields: map[string]string{"merchant": "x\x00y"}},
		"oversize":         {Type: "Order", Fields: map[string]string{"merchant": strings.Repeat("界", MaxStringRunes+1)}},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := ProjectImported([]ImportedRecord{good, bad})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "records[1]")
			assert.NotContains(t, err.Error(), "private")
			assert.Empty(t, result.Records)
		})
	}
	_, err := ProjectImported(make([]ImportedRecord, MaxRecords+1))
	require.ErrorContains(t, err, "at most")
}

func TestInvoiceDollarAmountOnlyAllowedInMarkup(t *testing.T) {
	got := Extract(Input{HTML: markup(`{"@type":"https://schema.org/Invoice","totalPaymentDue":{"price":"$70.00"}}`)})
	require.Len(t, got.Records, 1)
	assert.Equal(t, jsontext.Value("70.00"), got.Records[0].Fields["amount"].Value)

	_, err := ProjectImported([]ImportedRecord{{Type: "Invoice", Fields: map[string]string{"amount": "$70.00"}}})
	require.Error(t, err)
}
