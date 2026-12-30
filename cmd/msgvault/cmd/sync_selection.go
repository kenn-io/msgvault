package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

func syncSourceSelector(cmd *cobra.Command, args []string) (sourceops.Selector, bool, error) {
	account := ""
	if len(args) == 1 {
		account = strings.TrimSpace(args[0])
	}
	flag := cmd.Flags().Lookup("source-id")
	if flag == nil || !flag.Changed {
		return sourceops.Selector{Account: account}, account != "", nil
	}
	sourceID, err := cmd.Flags().GetInt64("source-id")
	if err != nil {
		return sourceops.Selector{}, false, fmt.Errorf("read --source-id flag: %w", err)
	}
	switch {
	case sourceID <= 0:
		return sourceops.Selector{}, false, errors.New("source ID must be positive")
	case account != "":
		return sourceops.Selector{}, false, errors.New("account and source ID are mutually exclusive")
	default:
		return sourceops.Selector{SourceID: sourceID, SourceIDSet: true}, true, nil
	}
}

// incrementalSyncSelector resolves the account for an incremental sync and
// rejects --recover-expired-history unless it names one account or source.
func incrementalSyncSelector(cmd *cobra.Command, args []string) (sourceops.Selector, bool, error) {
	selector, selectorSet, err := syncSourceSelector(cmd, args)
	if err == nil && syncRecoverExpiredHistory && !selectorSet {
		err = errors.New("--recover-expired-history requires one explicit Gmail account or --source-id")
	}
	return selector, selectorSet, err
}

func activeSyncSources(sources []*store.Source) []*store.Source {
	active := make([]*store.Source, 0, len(sources))
	for _, source := range sources {
		if source.MergedIntoSourceID == 0 {
			active = append(active, source)
		}
	}
	return active
}
