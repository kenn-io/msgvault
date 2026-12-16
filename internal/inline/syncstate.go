package inline

import (
	"encoding/json/v2"
	"errors"
	"fmt"
)

// ChatState separates incomplete older history from a pinned newest-message
// scan. Cursor positions move only after each message snapshot is durable.
type ChatState struct {
	Initialized   bool  `json:"initialized,omitempty"`
	Head          int64 `json:"head,omitempty"`
	HistoryBefore int64 `json:"history_before,omitempty"`
	HistoryDone   bool  `json:"history_done,omitempty"`
	ScanActive    bool  `json:"scan_active,omitempty"`
	ScanBefore    int64 `json:"scan_before,omitempty"`
	ScanHead      int64 `json:"scan_head,omitempty"`
	ScanFloor     int64 `json:"scan_floor,omitempty"`
	PendingEdit   int64 `json:"pending_edit,omitzero"`
	EditCheckedAt int64 `json:"edit_checked_at,omitzero"`
	RepairActive  bool  `json:"repair_active,omitempty"`
	RepairBefore  int64 `json:"repair_before,omitempty"`
	RepairHead    int64 `json:"repair_head,omitempty"`
}

// SyncState holds every chat's cursors. PassDone lists chats the current pass
// has already visited, so a pass interrupted on every run still completes.
type SyncState struct {
	Account       string                `json:"account"`
	NextChatID    int64                 `json:"next_chat_id,omitempty"`
	RepairPending bool                  `json:"repair_pending,omitempty"`
	RepairScope   []int64               `json:"repair_scope,omitempty"`
	PassDone      []int64               `json:"pass_done,omitempty"`
	Chats         map[string]*ChatState `json:"chats"`
}

func LoadSyncState(blob, account string) (*SyncState, error) {
	state := &SyncState{Account: account, Chats: map[string]*ChatState{}}
	if blob == "" {
		return state, nil
	}
	if err := json.Unmarshal([]byte(blob), state); err != nil {
		return nil, fmt.Errorf("decode Inline checkpoint: %w", err)
	}
	if state.Account != account || state.Chats == nil {
		return nil, errors.New("inline checkpoint belongs to another account or is incomplete")
	}
	if state.NextChatID < 0 || state.NextChatID > MaxID {
		return nil, errors.New("invalid Inline next chat cursor")
	}
	seen := map[int64]bool{}
	for _, id := range state.RepairScope {
		if !validID(id) || seen[id] {
			return nil, errors.New("invalid Inline repair scope")
		}
		seen[id] = true
	}
	clear(seen)
	for _, id := range state.PassDone {
		if !validID(id) || seen[id] {
			return nil, errors.New("invalid Inline pass progress")
		}
		seen[id] = true
	}
	for key, chat := range state.Chats {
		if chat == nil {
			return nil, fmt.Errorf("inline checkpoint chat %q is null", key)
		}
		for _, id := range []int64{chat.Head, chat.HistoryBefore, chat.ScanBefore, chat.ScanHead, chat.ScanFloor, chat.RepairBefore, chat.RepairHead} {
			if id < 0 || id > MaxID {
				return nil, errors.New("invalid Inline checkpoint cursor")
			}
		}
		if chat.ScanActive && (!chat.Initialized || (chat.ScanHead > 0 && chat.ScanHead < chat.ScanFloor)) {
			return nil, errors.New("invalid Inline scan bounds")
		}
		if chat.EditCheckedAt < 0 || chat.EditCheckedAt > 253402300799 { // Last Unix second in year 9999.
			return nil, errors.New("invalid Inline edit check time")
		}
		if chat.PendingEdit != 0 && (!chat.ScanActive || chat.PendingEdit <= chat.ScanFloor ||
			chat.PendingEdit > chat.Head || (chat.ScanBefore != 0 && chat.PendingEdit >= chat.ScanBefore)) {
			return nil, errors.New("invalid Inline pending edit")
		}
	}
	return state, nil
}

func (s *SyncState) Marshal() (string, error) {
	data, err := json.Marshal(s, json.Deterministic(true))
	return string(data), err
}
func (s *SyncState) chat(id int64) *ChatState {
	key := chatKey(id)
	if s.Chats[key] == nil {
		s.Chats[key] = &ChatState{}
	}
	return s.Chats[key]
}
