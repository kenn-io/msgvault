package githubsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const SourceType = "github"

type threadState struct {
	Repo          string     `json:"-"`
	Number        int        `json:"-"`
	Discussion    bool       `json:"-"`
	FutureVersion bool       `json:"-"`
	ETag          string     `json:"etag,omitempty"`
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
	ClosedAt      *time.Time `json:"closed_at,omitempty"`
}

func (t threadState) key() string {
	if t.Discussion {
		return fmt.Sprintf("%s/discussions/%d", t.Repo, t.Number)
	}
	return fmt.Sprintf("%s#%d", t.Repo, t.Number)
}

func saveThread(ctx context.Context, st *store.Store, sourceID int64, state threadState) error {
	id, err := st.EnsureConversationWithTypeContext(ctx, sourceID, state.key(), "github_thread", "")
	if err != nil {
		return err
	}
	metadata, err := st.GetConversationMetadataContext(ctx, id)
	if err != nil {
		return err
	}
	obj := map[string]json.RawMessage{}
	if metadata.Valid && metadata.String != "" {
		if err := json.Unmarshal([]byte(metadata.String), &obj); err != nil {
			return err
		}
	}
	value, err := json.Marshal(state)
	if err != nil {
		return err
	}
	obj["github_v1"] = value
	encoded, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return st.SetConversationMetadataContext(ctx, id, sql.NullString{String: string(encoded), Valid: true})
}

func followedThreads(ctx context.Context, st *store.Store, sourceID int64) ([]threadState, error) {
	ids, err := st.ListSourceConversationIDsContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	metadata, err := st.ConversationMetadataBatchContext(ctx, sourceID, ids)
	if err != nil {
		return nil, err
	}
	threads := make([]threadState, 0, len(ids))
	for _, id := range ids {
		var state threadState
		if parts := strings.Split(id, "/discussions/"); len(parts) == 2 {
			state.Repo = parts[0]
			state.Number, err = strconv.Atoi(parts[1])
			state.Discussion = true
		} else if parts := strings.Split(id, "#"); len(parts) == 2 {
			state.Repo = parts[0]
			state.Number, err = strconv.Atoi(parts[1])
		} else {
			return nil, fmt.Errorf("invalid GitHub thread %q", id)
		}
		if err != nil || state.Number <= 0 {
			return nil, fmt.Errorf("invalid GitHub thread %q", id)
		}
		raw := metadata[id]
		if raw.Valid && raw.String != "" {
			obj := map[string]json.RawMessage{}
			if err := json.Unmarshal([]byte(raw.String), &obj); err != nil {
				return nil, err
			}
			for key := range obj {
				if version, err := strconv.Atoi(strings.TrimPrefix(key, "github_v")); strings.HasPrefix(key, "github_v") && err == nil && version > 1 {
					state.FutureVersion = true
				}
			}
			if value, ok := obj["github_v1"]; ok && !state.FutureVersion {
				if err := json.Unmarshal(value, &state); err != nil {
					return nil, err
				}
			}
		}
		threads = append(threads, state)
	}
	slices.SortStableFunc(threads, func(a, b threadState) int {
		switch {
		case a.CheckedAt == nil && b.CheckedAt == nil:
			return 0
		case a.CheckedAt == nil:
			return -1
		case b.CheckedAt == nil:
			return 1
		default:
			return a.CheckedAt.Compare(*b.CheckedAt)
		}
	})
	return threads, nil
}
