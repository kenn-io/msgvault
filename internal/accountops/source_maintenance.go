package accountops

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

// SettingsStore keeps maintenance capabilities out of read-only adapters.
type SettingsStore interface {
	Store
	UpdateSourceSettingsContext(ctx context.Context, sourceID int64, update store.SourceSettingsUpdate) (store.SourceSettings, error)
}

type MergeStore interface {
	sourceops.Store
	MergeSourcesContext(ctx context.Context, req store.MergeSourcesRequest) (store.SourceMergeResult, error)
}

// AccountMergeResult adds what the daemon did beside the archive.
type AccountMergeResult struct {
	store.SourceMergeResult

	// AgentTokensEnded lists the labels of agent tokens that stop working, because
	// the merge would let them read more messages than they were issued for.
	AgentTokensEnded []string `json:"agent_tokens_ended,omitempty" doc:"Labels of agent tokens that the merge ends, or would end in a dry run, because it adds messages they were not issued for."`
}

// MergeRequest requires an exact selector for each endpoint.
type MergeRequest struct {
	From            string `json:"from,omitempty"`
	Into            string `json:"into,omitempty"`
	FromSourceID    int64  `json:"from_source_id,omitzero"`
	IntoSourceID    int64  `json:"into_source_id,omitzero"`
	FromSourceIDSet bool   `json:"-"`
	IntoSourceIDSet bool   `json:"-"`
	DryRun          bool   `json:"dry_run"`
	DryRunSet       bool   `json:"-"`
}

func (r *MergeRequest) UnmarshalJSON(data []byte) error {
	type request MergeRequest
	var decoded request
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, decoded.FromSourceIDSet = fields["from_source_id"]
	_, decoded.IntoSourceIDSet = fields["into_source_id"]
	decoded.DryRunSet = string(fields["dry_run"]) == "true" || string(fields["dry_run"]) == "false"
	*r = MergeRequest(decoded)
	return nil
}

func UpdateAccount(ctx context.Context, st SettingsStore, req UpdateRequest) (UpdateResult, error) {
	account := strings.TrimSpace(req.Account)
	email := strings.TrimSpace(req.Email)
	if account != "" && email != "" && account != email {
		return UpdateResult{}, opserr.Invalid(errors.New("account and email selectors are mutually exclusive"))
	}
	if account == "" {
		account = email
	}
	source, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: account, SourceID: req.SourceID, SourceIDSet: req.SourceIDSet})
	if err != nil {
		return UpdateResult{}, err
	}
	update := store.SourceSettingsUpdate{Alias: req.Alias, HistoryOnly: req.HistoryOnly, AcceptReanchor: req.AcceptReanchor}
	if req.DisplayName != "" {
		update.DisplayName = &req.DisplayName
	}
	settings, err := st.UpdateSourceSettingsContext(ctx, source.ID, update)
	if err != nil {
		return UpdateResult{}, maintenanceError(err)
	}
	displayName := source.DisplayName.String
	if update.DisplayName != nil {
		displayName = *update.DisplayName
	}
	return UpdateResult{Email: source.Identifier, Identifier: source.Identifier, DisplayName: displayName, Alias: settings.Alias, HistoryOnly: settings.HistoryOnly, ReanchorRequired: settings.ReanchorRequired}, nil
}

// MergeAccounts merges one source into another. endTokens stops the agent tokens
// that the merge would widen. Its result is told whether the merge happened, and
// names the tokens that ended or, in a dry run, would end.
func MergeAccounts(
	ctx context.Context, st MergeStore, req MergeRequest,
	endTokens func(ctx context.Context, from, into *store.Source, dryRun bool) (finish func(merged bool) []string, err error),
) (AccountMergeResult, error) {
	if !req.DryRunSet {
		return AccountMergeResult{}, opserr.Invalid(errors.New("dry_run must be explicitly true or false"))
	}
	from, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: req.From, SourceID: req.FromSourceID, SourceIDSet: req.FromSourceIDSet})
	if err != nil {
		return AccountMergeResult{}, err
	}
	into, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: req.Into, SourceID: req.IntoSourceID, SourceIDSet: req.IntoSourceIDSet})
	if err != nil {
		return AccountMergeResult{}, err
	}
	merge := store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID, DryRun: req.DryRun}
	if from.MergedIntoSourceID != 0 {
		// A retired source has nothing left to move, so no token would widen.
		result, err := st.MergeSourcesContext(ctx, merge)
		if err != nil {
			return AccountMergeResult{SourceMergeResult: result}, maintenanceError(err)
		}
		return AccountMergeResult{SourceMergeResult: result}, nil
	}
	finish, err := endTokens(ctx, from, into, req.DryRun)
	if err != nil {
		return AccountMergeResult{}, opserr.Invalid(err)
	}
	result, err := st.MergeSourcesContext(ctx, merge)
	if err != nil {
		// The owner must learn which tokens ended, also when the merge failed.
		var ended []string
		if maybe := !req.DryRun && mergeMayHaveHappened(ctx, st, merge, err); maybe {
			ended = finish(true)
		} else {
			finish(false)
		}
		return AccountMergeResult{SourceMergeResult: result, AgentTokensEnded: ended}, maintenanceError(err)
	}
	if result.AlreadyMerged {
		finish(false)
		return AccountMergeResult{SourceMergeResult: result}, nil
	}
	return AccountMergeResult{SourceMergeResult: result, AgentTokensEnded: finish(!req.DryRun)}, nil
}

// mergeMayHaveHappened reports whether a merge can be in the archive although it
// returned an error, for example because the connection was lost afterwards.
func mergeMayHaveHappened(ctx context.Context, st MergeStore, merge store.MergeSourcesRequest, err error) bool {
	if refusedMerge(err) {
		return false
	}
	merge.DryRun = true
	// The request can already be canceled, but the answer is still needed.
	// A refusal here proves nothing: the lost merge can still be saving, or can
	// have retired the source while this call waited for it.
	state, err := st.MergeSourcesContext(context.WithoutCancel(ctx), merge)
	return err != nil || state.AlreadyMerged
}

func refusedMerge(err error) bool {
	return errors.Is(err, store.ErrSourceRetired) || errors.Is(err, store.ErrSourceMergeInvalid) ||
		errors.Is(err, store.ErrSyncAlreadyActive) || errors.Is(err, store.ErrSourceNotFound)
}

func maintenanceError(err error) error {
	if errors.Is(err, store.ErrSourceSettingsInvalid) || errors.Is(err, store.ErrSourceRetired) || errors.Is(err, store.ErrSourceMergeInvalid) || errors.Is(err, store.ErrSyncAlreadyActive) {
		return opserr.Invalid(err)
	}
	if errors.Is(err, store.ErrSourceNotFound) {
		return opserr.NotFound(err)
	}
	return opserr.Internal(fmt.Errorf("source maintenance: %w", err))
}
