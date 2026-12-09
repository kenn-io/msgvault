package githubsync

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const SourceType = "github"

type threadState struct {
	RepoID        int64     `json:"-"`
	Number        int       `json:"-"`
	NodeID        string    `json:"-"`
	Discussion    bool      `json:"-"`
	FutureVersion bool      `json:"-"`
	Malformed     bool      `json:"-"`
	ETag          string    `json:"etag,omitempty"`
	PullETag      string    `json:"pull_etag,omitempty"`
	PullRequest   bool      `json:"pull_request,omitempty"`
	CheckedAt     time.Time `json:"checked_at,omitzero"`
}

func (t threadState) key() string {
	if t.Discussion {
		return t.NodeID
	}
	return fmt.Sprintf("%d#%d", t.RepoID, t.Number)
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
	obj := map[string]jsontext.Value{}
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
		state := threadState{NodeID: id, Discussion: !strings.Contains(id, "#")}
		if _, err := fmt.Sscanf(id, "%d#%d", &state.RepoID, &state.Number); !state.Discussion && err != nil {
			return nil, fmt.Errorf("invalid GitHub thread %q: %w", id, err)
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
	obj := map[string]jsontext.Value{}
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
