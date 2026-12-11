package githubsync

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

const SourceType = "github"

type threadState struct {
	RepoID      int64     `json:"-"`
	Number      int       `json:"-"`
	NodeID      string    `json:"-"`
	Discussion  bool      `json:"-"`
	Malformed   bool      `json:"-"`
	ETag        string    `json:"etag,omitempty"`
	PullETag    string    `json:"pull_etag,omitempty"`
	PullRequest bool      `json:"pull_request,omitempty"`
	CheckedAt   time.Time `json:"checked_at,omitzero"`
	// ActivityAt is the newest discovered activity already handled: an
	// event time for issues and pull requests, updatedAt for discussions.
	ActivityAt time.Time `json:"activity_at,omitzero"`
	ClosedAt   time.Time `json:"closed_at,omitzero"`
	// Unfollowed threads are not polled until discovery reports newer activity.
	Unfollowed bool `json:"unfollowed,omitempty"`
	// discovered is the newest activity this run's discovery reported.
	discovered time.Time
	// gone marks a discussion GitHub reported deleted or inaccessible.
	gone bool
}

// closedFollowWindow is how long a closed issue or pull request keeps being
// polled for late replies.
const closedFollowWindow = 30 * 24 * time.Hour

// fresh reports discovered activity newer than what the archive handled.
func (t threadState) fresh() bool { return t.discovered.After(t.ActivityAt) }

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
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
	value, ok := obj["github_v1"]
	return !ok || json.Unmarshal(value, state) == nil
}
