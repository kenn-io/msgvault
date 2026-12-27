package contactform

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestPeopleAttributeDraftParsing(t *testing.T) {
	timestamp := time.Date(2026, 8, 21, 15, 4, 5, 123456789, time.UTC)
	tests := []struct {
		name       string
		definition store.AttributeDefinition
		draft      string
		want       store.AttributeValue
	}{
		{name: "text", definition: tuitest.EditableDefinition("text", "Text", store.AttributeValueText, store.AttributeFieldText, store.AttributeCardinalitySingle), draft: "  raw text  ", want: tuitest.TextValue("  raw text  ")},
		{name: "long text", definition: tuitest.EditableDefinition("long", "Long", store.AttributeValueText, store.AttributeFieldTextarea, store.AttributeCardinalitySingle), draft: "line one\nline two", want: tuitest.TextValue("line one\nline two")},
		{name: "number", definition: tuitest.EditableDefinition("number", "Number", store.AttributeValueReal, store.AttributeFieldText, store.AttributeCardinalitySingle), draft: "3.25", want: store.AttributeValue{Type: store.AttributeValueReal, Real: new(3.25)}},
		{name: "checkbox", definition: tuitest.EditableDefinition("checkbox", "Checkbox", store.AttributeValueBoolean, store.AttributeFieldCheckbox, store.AttributeCardinalitySingle), draft: "TRUE", want: store.AttributeValue{Type: store.AttributeValueBoolean, Boolean: new(true)}},
		{name: "date", definition: tuitest.EditableDefinition("date", "Date", store.AttributeValueDate, store.AttributeFieldDate, store.AttributeCardinalitySingle), draft: "2024-02-29", want: store.AttributeValue{Type: store.AttributeValueDate, Date: new("2024-02-29")}},
		{name: "datetime", definition: tuitest.EditableDefinition("datetime", "Datetime", store.AttributeValueTimestamp, store.AttributeFieldTimestamp, store.AttributeCardinalitySingle), draft: timestamp.Format(time.RFC3339Nano), want: store.AttributeValue{Type: store.AttributeValueTimestamp, Timestamp: &timestamp}},
		{name: "URL", definition: tuitest.EditableDefinition("url", "URL", store.AttributeValueText, store.AttributeFieldURL, store.AttributeCardinalitySingle), draft: "https://example.test/a", want: tuitest.TextValue("https://example.test/a")},
		{name: "email", definition: tuitest.EditableDefinition("email", "Email", store.AttributeValueText, store.AttributeFieldEmail, store.AttributeCardinalitySingle), draft: "alice@example.test", want: tuitest.TextValue("alice@example.test")},
		{name: "phone", definition: tuitest.EditableDefinition("phone", "Phone", store.AttributeValueText, store.AttributeFieldPhone, store.AttributeCardinalitySingle), draft: "+1 555 0100", want: tuitest.TextValue("+1 555 0100")},
		{name: "JSON", definition: tuitest.EditableDefinition("json", "JSON", store.AttributeValueJSON, store.AttributeFieldJSON, store.AttributeCardinalitySingle), draft: ` {"enabled":true} `, want: store.AttributeValue{Type: store.AttributeValueJSON, JSON: json.RawMessage(` {"enabled":true} `)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDraft(tt.definition, tt.draft)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPeopleAttributeDraftParsingRejectsMalformedValues(t *testing.T) {
	tests := []struct {
		name       string
		definition store.AttributeDefinition
		draft      string
	}{
		{name: "blank text", definition: tuitest.EditableDefinition("text", "Text", store.AttributeValueText, store.AttributeFieldText, store.AttributeCardinalitySingle), draft: "   "},
		{name: "number", definition: tuitest.EditableDefinition("number", "Number", store.AttributeValueReal, store.AttributeFieldText, store.AttributeCardinalitySingle), draft: "3.2x"},
		{name: "number wrong widget", definition: tuitest.EditableDefinition("number", "Number", store.AttributeValueReal, store.AttributeFieldTextarea, store.AttributeCardinalitySingle), draft: "3.2"},
		{name: "checkbox", definition: tuitest.EditableDefinition("checkbox", "Checkbox", store.AttributeValueBoolean, store.AttributeFieldCheckbox, store.AttributeCardinalitySingle), draft: "yes"},
		{name: "date shape", definition: tuitest.EditableDefinition("date", "Date", store.AttributeValueDate, store.AttributeFieldDate, store.AttributeCardinalitySingle), draft: "2026-2-03"},
		{name: "date calendar", definition: tuitest.EditableDefinition("date", "Date", store.AttributeValueDate, store.AttributeFieldDate, store.AttributeCardinalitySingle), draft: "2026-02-30"},
		{name: "datetime", definition: tuitest.EditableDefinition("datetime", "Datetime", store.AttributeValueTimestamp, store.AttributeFieldTimestamp, store.AttributeCardinalitySingle), draft: "2026-08-21 12:00"},
		{name: "JSON", definition: tuitest.EditableDefinition("json", "JSON", store.AttributeValueJSON, store.AttributeFieldJSON, store.AttributeCardinalitySingle), draft: `{"missing":}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseDraft(tt.definition, tt.draft)
			require.Error(t, err)
		})
	}
}
