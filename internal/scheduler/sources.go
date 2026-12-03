package scheduler

import "go.kenn.io/msgvault/internal/store"

// SelectSyncSources selects the sources a scheduled label will sync.
func SelectSyncSources(rows []*store.Source, identifier string) ([]*store.Source, bool) {
	// Collect first occurrence of each syncable type.
	seen := make(map[string]*store.Source, 4)
	retiredMatch := false
	for _, src := range rows {
		if src.MergedIntoSourceID != 0 {
			switch src.SourceType {
			case "", "gmail", "imap", "msmail", "teams", "discord":
				retiredMatch = true
			}
			continue
		}
		switch src.SourceType {
		case "gmail", "imap", "msmail", "teams":
			if _, dup := seen[src.SourceType]; !dup {
				seen[src.SourceType] = src
			}
		case "discord":
			// Guild display names are not stable or unique. Scheduled Discord
			// jobs must use the exact guild snowflake as their key.
			if src.Identifier == identifier {
				seen[src.SourceType] = src
			}
		}
	}

	// Return in stable order: gmail, imap, msmail, teams, discord.
	var result []*store.Source
	for _, t := range []string{"gmail", "imap", "msmail", "teams", "discord"} {
		if src, ok := seen[t]; ok {
			result = append(result, src)
		}
	}
	return result, retiredMatch
}
