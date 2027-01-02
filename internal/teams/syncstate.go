package teams

import "encoding/json/v2"

// SyncState holds per-conversation incremental cursors, persisted as JSON in
// sync_runs.cursor_after. Chats use a max-lastModifiedDateTime timestamp;
// channels use an @odata.deltaLink for posts and a thread activity time for replies.
type SyncState struct {
	Chats          map[string]string `json:"chats"` // chatID -> max lastModifiedDateTime (RFC3339)
	ChannelReplies map[string]string `json:"channel_replies"`
	Channels       map[string]string `json:"channels"` // "teamID/channelID" -> deltaLink
}

func NewSyncState() *SyncState {
	return &SyncState{ChannelReplies: map[string]string{}, Chats: map[string]string{}, Channels: map[string]string{}}
}

func LoadSyncState(blob string) (*SyncState, error) {
	s := NewSyncState()
	if blob == "" {
		return s, nil
	}
	if err := json.Unmarshal([]byte(blob), s); err != nil {
		return nil, err
	}
	if s.Chats == nil {
		s.Chats = map[string]string{}
	}
	if s.Channels == nil {
		s.Channels = map[string]string{}
	}
	if s.ChannelReplies == nil {
		s.ChannelReplies = map[string]string{}
	}
	return s, nil
}

func (s *SyncState) Marshal() (string, error) {
	b, err := json.Marshal(s, json.Deterministic(true))
	return string(b), err
}

func (s *SyncState) ChatCursor(chatID string) string     { return s.Chats[chatID] }
func (s *SyncState) SetChatCursor(chatID, cursor string) { s.Chats[chatID] = cursor }
func (s *SyncState) ChannelDelta(key string) string      { return s.Channels[key] }
func (s *SyncState) SetChannelDelta(key, link string)    { s.Channels[key] = link }

func (s *SyncState) ChannelReplyCursor(key string) string     { return s.ChannelReplies[key] }
func (s *SyncState) SetChannelReplyCursor(key, cursor string) { s.ChannelReplies[key] = cursor }
