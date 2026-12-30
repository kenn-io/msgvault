package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const migrationLegacyIdentity = "legacy_identity_to_per_account"

// PendingLegacyIdentitySourcesContext lists sources for which the daemon
// may need to confirm a default address before applying legacy aliases.
func (s *Store) PendingLegacyIdentitySourcesContext(ctx context.Context, addresses []string) ([]*Source, error) {
	if !slices.ContainsFunc(addresses, func(a string) bool { return strings.TrimSpace(a) != "" }) {
		return nil, nil
	}
	applied, err := s.IsMigrationAppliedContext(ctx, migrationLegacyIdentity, 1)
	if err != nil || applied {
		return nil, err
	}
	return s.ListSourcesContext(ctx, "")
}

// MigrateLegacyIdentityConfig migrates a list of legacy global identity
// addresses into per-account confirmed records. It runs at most once:
// subsequent calls are no-ops, marked by the
// "legacy_identity_to_per_account" entry in applied_migrations. An
// empty or blank-only address list still marks the migration applied so
// a later config change does not re-run the migration unexpectedly.
//
// Returns (applied bool, deferred bool, sourceCount int, addressCount int, err error).
//
//	applied:      true if this call performed the migration; false if
//	              already applied or no addresses to migrate.
//	deferred:     true when legacy addresses are configured but no
//	              sources exist yet, so the migration is parked until
//	              the user adds an account. Distinguishable from the
//	              "already applied" / "no addresses" no-ops.
//	sourceCount:  number of accounts that received identity records.
//	addressCount: number of distinct addresses migrated (per source).
//
// Migration semantics: every existing source receives a copy of every
// legacy address. After this call, the legacy [identity] config block
// is no longer load-bearing; the dedup engine should read from
// account_identities instead.
func (s *Store) MigrateLegacyIdentityConfig(addresses []string) (applied, deferred bool, sourceCount, addressCount int, err error) {
	return s.MigrateLegacyIdentityConfigContext(context.Background(), addresses)
}

// MigrateLegacyIdentityConfigContext is the request-aware form of
// MigrateLegacyIdentityConfig.
func (s *Store) MigrateLegacyIdentityConfigContext(
	ctx context.Context,
	addresses []string,
) (applied, deferred bool, sourceCount, addressCount int, err error) {
	already, err := s.IsMigrationAppliedContext(ctx, migrationLegacyIdentity, 1)
	if err != nil {
		return false, false, 0, 0, err
	}
	if already {
		return false, false, 0, 0, nil
	}

	// Normalize addresses: trim whitespace, drop empties, deduplicate
	// using the same case-aware rule as the rest of the identity
	// subsystem (NormalizeIdentifierForCompare). Preserves first-seen
	// casing for storage so synthetic identifiers (Matrix MXIDs, chat
	// handles) keep their original case.
	seen := make(map[string]struct{}, len(addresses))
	var normalized []string
	for _, addr := range addresses {
		a := strings.TrimSpace(addr)
		if a == "" {
			continue
		}
		key := NormalizeIdentifierForCompare(a)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, a)
	}

	if len(normalized) == 0 {
		if err := s.MarkMigrationAppliedContext(ctx, migrationLegacyIdentity, 1); err != nil {
			return false, false, 0, 0, err
		}
		return false, false, 0, 0, nil
	}

	sources, err := s.ListSourcesContext(ctx, "")
	if err != nil {
		return false, false, 0, 0, fmt.Errorf("list sources for identity migration: %w", err)
	}

	// If the user has legacy [identity] addresses configured but no
	// sources exist yet (typical at init-db time, or before the first
	// `add-account`), defer the migration. Marking it applied now would
	// permanently drop the addresses on the floor: the next account the
	// user adds would never receive them. Leave the sentinel unmarked
	// and let the next command run after a source exists pick it up.
	//
	// Report the post-normalization address count so the deferred
	// notice doesn't overstate (raw input may include blanks/dupes).
	if len(sources) == 0 {
		return false, true, 0, len(normalized), nil
	}

	// Legacy [identity] block holds email-shaped addresses only. If no
	// existing source has an email-shaped identity column, defer rather
	// than mark the migration applied — otherwise the addresses get
	// permanently dropped on the floor when the user later adds an
	// email source. Same defer contract as the no-sources branch above.
	eligibleSources := 0
	for _, src := range sources {
		if SourceTypeUsesEmailIdentity(src.SourceType) {
			eligibleSources++
		}
	}
	if eligibleSources == 0 {
		return false, true, 0, len(normalized), nil
	}

	pending := make(map[int64][]int64)
	if err := s.withTxContext(ctx, func(tx *loggedTx) error {
		clear(pending)
		// Fast path first, read-only: this migration runs on every store
		// open, and the marker check must not take any write lock — an
		// unconditional identity-row write here would add a WAL commit and
		// a serialization point on one archive_metadata row to every open.
		alreadyApplied, err := s.legacyIdentityMigrationAppliedTx(ctx, tx)
		if err != nil || alreadyApplied {
			return err
		}

		// Take the identity-mutation row lock before any account_identities
		// write, mirroring AddAccountIdentity/RemoveAccountIdentity. Every
		// identity-revision writer must acquire this row FIRST:
		// BeginExclusive takes it before LOCK TABLE (which covers
		// account_identities), so a late acquisition — after the inserts
		// below — would invert the order and deadlock against a concurrent
		// serialized source removal. Re-check the marker under the lock: a
		// concurrent open may have applied the migration while we waited.
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		alreadyApplied, err = s.legacyIdentityMigrationAppliedTx(ctx, tx)
		if err != nil || alreadyApplied {
			return err
		}

		insertedAny := false
		for _, src := range sources {
			// Legacy [identity] block holds email-shaped addresses only.
			// Skip non-email source types (whatsapp, imessage, sms,
			// google_voice*) so phone-keyed sources don't get email
			// identities written to them, which would distort dedup
			// sent-copy detection.
			if !SourceTypeUsesEmailIdentity(src.SourceType) {
				continue
			}
			var insertedForSource []string
			for _, addr := range normalized {
				// Comparison rule (email-shaped → case-insensitive;
				// everything else → case-sensitive) is shared with
				// AddAccountIdentity via the row-level merge helper,
				// which keys on the persisted address_key — see
				// mergeAccountIdentitySignalsTxWith.
				inserted, merr := s.mergeAccountIdentitySignalsTx(
					ctx, tx, src.ID, addr,
					[]string{"config_migration"}, newIdentifierMatch(addr),
				)
				if merr != nil {
					return fmt.Errorf("merge identity (source=%d, addr=%s): %w", src.ID, addr, merr)
				}
				if inserted {
					// A brand new identity row changes owner_participants
					// and the is_from_me derivation for this source,
					// exactly like AddAccountIdentity's insert branch —
					// see the matching comment there.
					insertedAny = true
					insertedForSource = append(insertedForSource, addr)
				}
			}
			if len(insertedForSource) > 0 {
				if err := refreshSourceMessageAttributionContext(ctx, tx, src.ID); err != nil {
					return fmt.Errorf("refresh migrated identity attribution (source=%d): %w", src.ID, err)
				}
				// A file import migrates after storing its messages, so
				// their account attribution must change with the identities.
				ids, err := s.markAccountAttributionPendingForAddressesTx(ctx, tx, src.ID, insertedForSource)
				if err != nil {
					return err
				}
				pending[src.ID] = ids
			}
		}

		// A daemon that started before this migration ran must not keep
		// serving a cache with is_from_me/owner_participants baked from
		// before these identities existed, so bump both revisions exactly
		// like AddAccountIdentity's insert path does — but only when this
		// call actually inserted a row; a re-run that only merged a signal
		// into an already-migrated address changes nothing those datasets
		// depend on.
		if insertedAny {
			if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
				return err
			}
			if err := s.bumpAccountIdentityRevisionContext(ctx, tx); err != nil {
				return err
			}
		}

		_, txErr := tx.ExecContext(ctx,
			s.dialect.InsertOrIgnore(`INSERT OR IGNORE INTO applied_migrations (name) VALUES (?)`),
			migrationLegacyIdentity,
		)
		return txErr
	}); err != nil {
		return false, false, 0, 0, fmt.Errorf("migrate legacy identity config: %w", err)
	}
	for sourceID, ids := range pending {
		s.deriveAccountAttributionAfterCommit(ctx, sourceID, ids)
	}

	return true, false, eligibleSources, len(normalized), nil
}

// StartupMigrationResult describes the outcome of RunStartupMigrations
// so callers can log accurately. Notice is the user-facing string to
// print to stderr (empty when nothing happened).
type StartupMigrationResult struct {
	// Applied is true when the legacy identity migration actually
	// inserted per-account identity rows on this call.
	Applied bool
	// Deferred is true when the migration was parked because no
	// source exists yet; addresses remain in the legacy config and
	// will migrate on the next command after a source is created.
	Deferred bool
	// SourceCount is the number of sources the addresses were
	// distributed across (only meaningful when Applied).
	SourceCount int
	// AddressCount is the post-normalization count of legacy
	// addresses (meaningful for both Applied and Deferred).
	AddressCount int
	// Notice is the user-facing string the caller should print.
	// Empty when there was nothing to report.
	Notice string
}

// RunStartupMigrations runs all one-time data migrations that should execute
// on every command launch. It is idempotent: already-applied migrations are
// skipped. legacyIdentityAddresses comes from cfg.Identity.Addresses.
//
// The returned StartupMigrationResult's Notice field is non-empty when the
// migration was performed (Applied) or when legacy addresses are parked
// because no source exists yet (Deferred). Caller should print Notice to
// stderr. The structured fields let the caller log the deferred and applied
// paths distinctly.
func (s *Store) RunStartupMigrations(legacyIdentityAddresses []string) (StartupMigrationResult, error) {
	return s.RunStartupMigrationsContext(context.Background(), legacyIdentityAddresses)
}

// RunStartupMigrationsContext is the request-aware form of
// RunStartupMigrations.
func (s *Store) RunStartupMigrationsContext(
	ctx context.Context,
	legacyIdentityAddresses []string,
) (StartupMigrationResult, error) {
	applied, deferred, sources, addrs, err := s.MigrateLegacyIdentityConfigContext(
		ctx,
		legacyIdentityAddresses,
	)
	if err != nil {
		return StartupMigrationResult{}, err
	}
	res := StartupMigrationResult{
		Applied:      applied,
		Deferred:     deferred,
		SourceCount:  sources,
		AddressCount: addrs,
	}
	switch {
	case deferred:
		res.Notice = fmt.Sprintf(
			"Notice: legacy [identity] config has %d address(es) but no accounts exist yet.\n"+
				"The migration will run on the next command after you add an account\n"+
				"(e.g. 'msgvault add-account ...').",
			addrs,
		)
	case applied:
		res.Notice = fmt.Sprintf(
			"Migrated legacy [identity] config to per-account identities (%d addresses across %d accounts).\n"+
				"Run 'msgvault identity list' to review per-account identities;\n"+
				"the [identity] block in config.toml is no longer used.",
			addrs, sources,
		)
	}
	return res, nil
}

// SourceTypeUsesEmailIdentity reports whether a source type is an email
// archive whose identity column holds email-shaped addresses. Used by
// the legacy [identity] migration to skip phone/handle-keyed sources
// (whatsapp, apple_messages, google_voice, synctech_sms) so email
// addresses don't get written to them, and by import commands to decide
// whether the account identifier should be confirmed as an email
// identity. Email-keyed chat/meeting sources (teams, gcal, granola,
// circleback) are deliberately excluded: they confirm their own
// identifier at add time, and the legacy [identity] block only ever
// described email-archive accounts.
// legacyIdentityMigrationAppliedTx reports whether the legacy identity
// migration marker is present, without taking any lock.
func (s *Store) legacyIdentityMigrationAppliedTx(ctx context.Context, tx *loggedTx) (bool, error) {
	var appliedMarker string
	err := tx.QueryRowContext(ctx,
		`SELECT name FROM applied_migrations WHERE name = ?`,
		migrationLegacyIdentity,
	).Scan(&appliedMarker)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	default:
		return false, fmt.Errorf("check migration %q in tx: %w", migrationLegacyIdentity, err)
	}
}

func SourceTypeUsesEmailIdentity(sourceType string) bool {
	switch sourceType {
	case "gmail", "imap", "o365", "msmail", "mbox", "hey", "apple-mail", "pst", "eml", "maildir":
		return true
	}
	return false
}
