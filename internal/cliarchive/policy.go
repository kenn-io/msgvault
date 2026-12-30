package cliarchive

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

type conversationPolicyView struct {
	store.ConversationPolicy

	SelectedOverride conversationpolicy.Tier `json:"selected_override,omitempty"`
	OverrideOrigin   string                  `json:"override_origin,omitempty"`
	Staged           bool                    `json:"staged"`
}

// ListPolicies reports effective tiers and the origin of each selected override.
func ListPolicies(ctx context.Context, st *store.Store, out io.Writer) error {
	rows, err := st.ListConversationPolicies(ctx)
	if err != nil {
		return err
	}
	views := make([]conversationPolicyView, 0, len(rows))
	settings, err := st.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		view := conversationPolicyView{ConversationPolicy: row}
		for _, override := range settings.Overrides {
			if override.SourceType == row.SourceType && override.SourceIdentifier == row.SourceIdentifier && override.ConversationID == row.ProviderID {
				view.SelectedOverride = override.Tier
				view.OverrideOrigin = "config"
			}
		}
		if row.Override != "" {
			view.SelectedOverride = row.Override
			view.OverrideOrigin = "cli"
		}
		views = append(views, view)
	}
	data, err := json.Marshal(views)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(out, string(data)); err != nil {
		return fmt.Errorf("write conversation policies: %w", err)
	}
	return nil
}
