package dbcore

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"

	"go.kenn.io/msgvault/internal/jsonexact"
)

func EqualJSON(first, second []byte) bool {
	decode := func(value []byte) (any, error) {
		decoder := jsontext.NewDecoder(bytes.NewReader(value), jsonexact.PreserveNumbers)

		var decoded any
		if err := json.UnmarshalDecode(decoder, &decoded); err != nil {
			return nil, err
		}
		return decoded, nil
	}
	firstValue, firstErr := decode(first)
	secondValue, secondErr := decode(second)
	return firstErr == nil && secondErr == nil && reflect.DeepEqual(firstValue, secondValue)
}
