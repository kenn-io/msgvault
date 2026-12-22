package discord

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/msgvault/internal/store"
)

type discordSyncConfig struct {
	ChannelNames map[string]string `json:"channel_names"`
	Other        jsontext.Value    `json:",inline"`
}

func readSyncConfig(ctx context.Context, st *store.Store, sourceID int64) (discordSyncConfig, error) {
	var cfg discordSyncConfig
	source, err := st.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return cfg, err
	}
	if source.SyncConfig.String != "" {
		err = json.Unmarshal([]byte(source.SyncConfig.String), &cfg)
	}
	return cfg, err
}

// Keep names for deleted channels, which Discord no longer lists.
func saveChannelNames(ctx context.Context, st *store.Store, sourceID int64, names map[string]string) (bool, error) {
	cfg, err := readSyncConfig(ctx, st, sourceID)
	if err != nil {
		return false, err
	}
	first := cfg.ChannelNames == nil
	if first {
		cfg.ChannelNames = make(map[string]string)
	}
	changed := first
	for id, name := range names {
		if cfg.ChannelNames[id] != name {
			cfg.ChannelNames[id] = name
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return false, err
	}
	return first, st.UpdateSourceSyncConfig(ctx, sourceID, string(data))
}

// Conversations supply thread names missing from the guild channel list.
func loadChannelNames(ctx context.Context, st *store.Store, sourceID int64) (map[string]string, error) {
	ids, err := st.ListSourceConversationIDsContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	names, err := st.ConversationTitlesBatchContext(ctx, sourceID, ids)
	if err != nil {
		return nil, err
	}
	cfg, err := readSyncConfig(ctx, st, sourceID)
	if err != nil {
		return nil, err
	}
	for id, name := range cfg.ChannelNames {
		if name != "" {
			names[id] = name
		}
	}
	return names, nil
}
