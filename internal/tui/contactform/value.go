package contactform

import (
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func (form *Model) valueDraft() string {
	if form.LongText {
		return form.ValueTextarea.Value()
	}
	return form.ValueInput.Value()
}

func parseDraft(
	definition store.AttributeDefinition, draft string,
) (store.AttributeValue, error) {
	invalid := func(format string, args ...any) (store.AttributeValue, error) {
		return store.AttributeValue{}, fmt.Errorf("invalid value: %s", fmt.Sprintf(format, args...))
	}
	if !supported(definition) {
		return invalid("type %s with field %s is not editable here",
			definition.ValueType, definition.FieldType)
	}
	switch definition.ValueType {
	case store.AttributeValueText:
		if strings.TrimSpace(draft) == "" {
			return invalid("value must not be blank")
		}
		return store.AttributeValue{Type: store.AttributeValueText, Text: &draft}, nil
	case store.AttributeValueReal:
		value, err := strconv.ParseFloat(draft, 64)
		if err != nil {
			return invalid("enter a number")
		}
		return store.AttributeValue{Type: store.AttributeValueReal, Real: &value}, nil
	case store.AttributeValueBoolean:
		value, err := strconv.ParseBool(draft)
		if err != nil {
			return invalid("enter true or false")
		}
		return store.AttributeValue{Type: store.AttributeValueBoolean, Boolean: &value}, nil
	case store.AttributeValueDate:
		value, err := time.Parse("2006-01-02", draft)
		if err != nil || value.Format("2006-01-02") != draft {
			return invalid("enter an exact YYYY-MM-DD date")
		}
		return store.AttributeValue{Type: store.AttributeValueDate, Date: &draft}, nil
	case store.AttributeValueTimestamp:
		value, err := time.Parse(time.RFC3339Nano, draft)
		if err != nil {
			return invalid("enter an RFC3339 date and time")
		}
		return store.AttributeValue{Type: store.AttributeValueTimestamp, Timestamp: &value}, nil
	case store.AttributeValueJSON:
		raw := jsontext.Value(draft)
		if !raw.IsValid() {
			return invalid("enter valid JSON")
		}
		return store.AttributeValue{Type: store.AttributeValueJSON, JSON: raw}, nil
	default:
		return invalid("type %s is not editable here", definition.ValueType)
	}
}

func Writable(definition store.AttributeDefinition) bool {
	return definition.IsActive && definition.UIEditable && definition.APIMutable &&
		supported(definition)
}

func supported(definition store.AttributeDefinition) bool {
	switch definition.ValueType {
	case store.AttributeValueText:
		switch definition.FieldType {
		case store.AttributeFieldText, store.AttributeFieldTextarea, store.AttributeFieldURL,
			store.AttributeFieldEmail, store.AttributeFieldPhone:
			return true
		case store.AttributeFieldSelect, store.AttributeFieldMultiselect,
			store.AttributeFieldCheckbox, store.AttributeFieldDate,
			store.AttributeFieldTimestamp, store.AttributeFieldDuration,
			store.AttributeFieldPerson, store.AttributeFieldOrganization,
			store.AttributeFieldJSON:
			return false
		}
	case store.AttributeValueInteger, store.AttributeValueRecordReference:
		return false
	case store.AttributeValueReal:
		return definition.FieldType == store.AttributeFieldText
	case store.AttributeValueBoolean:
		return definition.FieldType == store.AttributeFieldCheckbox
	case store.AttributeValueDate:
		return definition.FieldType == store.AttributeFieldDate
	case store.AttributeValueTimestamp:
		return definition.FieldType == store.AttributeFieldTimestamp
	case store.AttributeValueJSON:
		return definition.FieldType == store.AttributeFieldJSON
	}
	return false
}

func ValueString(value store.AttributeValue) string {
	switch value.Type {
	case store.AttributeValueText:
		if value.Text != nil {
			return *value.Text
		}
	case store.AttributeValueInteger:
		if value.Integer != nil {
			return strconv.FormatInt(*value.Integer, 10)
		}
	case store.AttributeValueReal:
		if value.Real != nil {
			return strconv.FormatFloat(*value.Real, 'g', -1, 64)
		}
	case store.AttributeValueBoolean:
		if value.Boolean != nil {
			return strconv.FormatBool(*value.Boolean)
		}
	case store.AttributeValueDate:
		if value.Date != nil {
			return *value.Date
		}
	case store.AttributeValueTimestamp:
		if value.Timestamp != nil {
			return value.Timestamp.Format(time.RFC3339Nano)
		}
	case store.AttributeValueJSON:
		return string(value.JSON)
	case store.AttributeValueRecordReference:
		return "—"
	}
	return "—"
}
