package wire

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

// ErrDraftUnsupported reports a chat response without a readable draft field.
var ErrDraftUnsupported = errors.New("beeper chat does not report a readable draft")

// DraftState is what a chat's composer holds. Other reports a draft with
// fields beyond text, such as attachments, which msgvault never overwrites.
type DraftState struct {
	Empty bool
	Text  string
	Other bool
}

// DraftState reads the composer draft from a chat response.
func (c Chat) DraftState() (DraftState, error) {
	if len(c.Draft) == 0 {
		return DraftState{}, ErrDraftUnsupported
	}
	if string(c.Draft) == "null" {
		return DraftState{Empty: true}, nil
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(c.Draft, &fields); err != nil || fields == nil {
		return DraftState{}, ErrDraftUnsupported
	}
	var state DraftState
	for key, value := range fields {
		if key != "text" {
			state.Other = true
			continue
		}
		if err := json.Unmarshal(value, &state.Text); err != nil {
			return DraftState{}, ErrDraftUnsupported
		}
	}
	return state, nil
}
