package githubsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const SourceType = "github"

type threadState struct {
	ID            int64      `json:"-"`
	RepoID        int64      `json:"-"`
	Number        int        `json:"-"`
	NodeID        string     `json:"-"`
	Discussion    bool       `json:"-"`
	FutureVersion bool       `json:"-"`
	Malformed     bool       `json:"-"`
	ETag          string     `json:"etag,omitempty"`
	PullETag      string     `json:"pull_etag,omitempty"`
	PullRequest   bool       `json:"pull_request,omitempty"`
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
}

func (t threadState) key() string {
	if t.Discussion {
		return t.NodeID
	}
	return fmt.Sprintf("%d#%d", t.RepoID, t.Number)
}

func saveThread(ctx context.Context, st *store.Store, sourceID int64, state threadState) error {
	id := state.ID
	if id == 0 {
		var err error
		id, err = st.EnsureConversationWithTypeContext(ctx, sourceID, state.key(), "github_thread", "")
		if err != nil {
			return err
		}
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
		if parts := strings.Split(id, "#"); len(parts) == 2 {
			state.RepoID, err = strconv.ParseInt(parts[0], 10, 64)
			if err == nil {
				state.Number, err = strconv.Atoi(parts[1])
			}
		} else {
			state.NodeID = id
			state.Discussion = true
		}
		if err != nil || (!state.Discussion && (state.RepoID <= 0 || state.Number <= 0)) || (state.Discussion && state.NodeID == "") {
			return nil, fmt.Errorf("invalid GitHub thread %q", id)
		}
		state.ID, err = st.EnsureConversationWithTypeContext(ctx, sourceID, id, "github_thread", "")
		if err != nil {
			return nil, err
		}
		state.Malformed = !decodeThreadMetadata(metadata[id], &state)
		threads = append(threads, state)
	}
	return threads, nil
}

func decodeThreadMetadata(raw sql.NullString, state *threadState) bool {
	if !raw.Valid || raw.String == "" {
		return true
	}
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(raw.String), &obj); err != nil {
		return false
	}
	for key := range obj {
		if version, err := strconv.Atoi(strings.TrimPrefix(key, "github_v")); strings.HasPrefix(key, "github_v") && err == nil && version > 1 {
			state.FutureVersion = true
		}
	}
	if value, ok := obj["github_v1"]; ok && !state.FutureVersion {
		return json.Unmarshal(value, state) == nil
	}
	return true
}
