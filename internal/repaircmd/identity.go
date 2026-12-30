package repaircmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/mail"
	"slices"
	"strings"

	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
)

// RepairIdentities confirms the own-address identity (and retro-attributes
// is_from_me) for every source of sourceType whose resolved account address is
// a valid email and is not already confirmed. When onlyIdentifier is non-empty,
// only a matching source identifier or resolved account address is considered.
// Cancellation stops before the next source and reaches each database call.
// Returns the number of sources repaired and any failures encountered.
func RepairIdentities(ctx context.Context, s *store.Store, sourceType, onlyIdentifier string, out io.Writer) (int, error) {
	sources, err := s.ListSourcesContext(ctx, "")
	if err != nil {
		return 0, fmt.Errorf("list sources: %w", err)
	}
	repaired := 0
	skipped := make(map[string]int)
	var failures []error
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		sourceIdentifier := strings.TrimSpace(src.Identifier)
		address := repairIdentityAddress(src)
		if onlyIdentifier != "" &&
			!strings.EqualFold(sourceIdentifier, onlyIdentifier) &&
			!store.EqualIdentifier(address, onlyIdentifier) {
			continue
		}
		selected := src.SourceType == sourceType
		if !selected && !store.SourceTypeUsesEmailIdentity(src.SourceType) {
			continue
		}
		parsed, parseErr := mail.ParseAddress(address)
		if parseErr != nil || parsed.Name != "" || !strings.EqualFold(parsed.Address, address) {
			continue // not one plain email address; nothing to attribute against
		}
		existing, lerr := s.ListAccountIdentitiesContext(ctx, src.ID)
		if lerr != nil {
			if !selected {
				continue
			}
			failures = append(failures,
				fmt.Errorf("list identities for %s: %w", sourceIdentifier, lerr))
			break
		}
		alreadyConfirmed := false
		for _, identity := range existing {
			if store.EqualIdentifier(identity.Address, address) {
				alreadyConfirmed = true
				break
			}
		}
		if alreadyConfirmed {
			continue // this account address is already confirmed
		}
		if !selected {
			skipped[src.SourceType]++
			continue
		}
		before := countFromMe(ctx, s, src.ID)
		// AddAccountIdentityContext's insert hook retro-attributes matching
		// messages in the same transaction (see store.addAccountIdentityContext).
		if err := s.AddAccountIdentityContext(ctx, src.ID, address, "identity-repair"); err != nil {
			_, _ = fmt.Fprintf(out, "  %s: FAILED: %v\n", sourceIdentifier, err)
			failures = append(failures, fmt.Errorf("add identity for %s: %w", sourceIdentifier, err))
			continue
		}
		after := countFromMe(ctx, s, src.ID)
		_, _ = fmt.Fprintf(out, "  %s: confirmed identity %s; is_from_me %d -> %d\n",
			sourceIdentifier, address, before, after)
		repaired++
	}
	for _, skippedType := range slices.Sorted(maps.Keys(skipped)) {
		hint := "--type " + skippedType
		if onlyIdentifier != "" {
			hint += " and the same identifier"
		}
		_, _ = fmt.Fprintf(out, "Skipped %d %s source(s) with an unconfirmed account address; re-run with %s.\n", skipped[skippedType], skippedType, hint)
	}
	if repaired > 0 {
		_, _ = fmt.Fprintln(out, "Activity and contacts update at the daemon's next refresh, or now with msgvault activity build.")
	}
	return repaired, errors.Join(failures...)
}

func repairIdentityAddress(src *store.Source) string {
	if src.SourceType != "imap" {
		return strings.TrimSpace(src.Identifier)
	}
	if src.SyncConfig.Valid {
		imapCfg, err := imapclient.ConfigFromJSON(src.SyncConfig.String)
		if err == nil && strings.TrimSpace(imapCfg.Username) != "" {
			return strings.TrimSpace(imapCfg.Username)
		}
	}
	if src.DisplayName.Valid {
		return strings.TrimSpace(src.DisplayName.String)
	}
	return ""
}

// countFromMe returns how many messages in a source are attributed to the
// account owner. Best-effort: a query error yields -1 (shown but non-fatal).
func countFromMe(ctx context.Context, s *store.Store, sourceID int64) int {
	var n int
	if err := s.DB().QueryRowContext(ctx,
		s.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND is_from_me = 1`),
		sourceID).Scan(&n); err != nil {
		return -1
	}
	return n
}
