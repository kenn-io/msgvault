package plaud

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeNotesAcceptsArrayAndWrappedInventory(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          []Note
		wantError     bool
	}{
		{"bare array", `[{"id":"note-1","data_type":"auto_sum_note","data_content":"Ship."}]`, []Note{{ID: "note-1", Type: "auto_sum_note", Content: "Ship."}}, false},
		{"wrapped inventory", `{"notes":[{"data_id":"o_1","data_type":"auto_sum_note","data_content":"Ship.","data_error_code":10,"data_tab_name":"Summary","data_link":"https://example.com/note?secret=temporary"}]}`, []Note{{ID: "o_1", Type: "auto_sum_note", Content: "Ship."}}, false},
		{"wrapped empty", `{"notes":[]}`, []Note{}, false},
		{"wrapped duplicate", `{"notes":[{"data_id":"o_1","data_type":"a"},{"data_id":"o_1","data_type":"b"}]}`, nil, true},
		{"wrapped fetch failure", `{"notes":[{"data_id":"o_1","data_type":"a","data_content_error":"fetch failed"}]}`, nil, true},
		{"object without notes", `{"data":[]}`, nil, true},
		{"null notes", `{"notes":null}`, nil, true},
		{"null", `null`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeNotes(jsontext.Value(tc.payload))
			if tc.wantError {
				require.ErrorIs(t, err, ErrContract)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
