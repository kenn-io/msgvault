package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

const (
	conversationPolicySettingsKey       = "conversation_policy_settings"
	conversationPolicyActivityExpiryKey = "conversation_policy_activity_expiry_checked_at"
	conversationPolicyRoomBatchSize     = 256
	maxPolicySnapshotAttempts           = 3
)

var errPolicySnapshotStale = errors.New("conversation policy read snapshot stale")

type ConversationPolicyRefresh struct {
	Revision               int64
	ChangedConversationIDs []int64
}

func (s *Store) bootstrapConversationPolicy(ctx context.Context) error {
	settings, err := s.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	if _, err := s.ConfigureConversationPolicy(ctx, settings, now); err != nil {
		return err
	}
	// Saved activity may have aged out while the archive was offline.
	_, err = s.ExpireConversationPolicy(ctx, now)
	return err
}

// ConversationPolicySettingsContext reads the persisted configuration without
// changing policy state. Each call returns independently decoded maps and slices.
func (s *Store) ConversationPolicySettingsContext(ctx context.Context) (conversationpolicy.Settings, error) {
	settings, _, err := s.conversationPolicySettingsWith(ctx, s.db)
	return settings, err
}

func (s *Store) conversationPolicySettingsTx(ctx context.Context, tx *loggedTx) (conversationpolicy.Settings, string, error) {
	return s.conversationPolicySettingsWith(ctx, tx)
}

func (s *Store) conversationPolicySettingsWith(ctx context.Context, q contextStatementQuerier) (conversationpolicy.Settings, string, error) {
	var raw string
	err := q.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), conversationPolicySettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationpolicy.DefaultSettings(), "", nil
	}
	if err != nil {
		return conversationpolicy.Settings{}, "", err
	}
	var settings conversationpolicy.Settings
	if err = json.Unmarshal([]byte(raw), &settings); err != nil {
		return settings, raw, err
	}
	return settings, raw, settings.Validate()
}

func (s *Store) setConversationPolicyMetadataTx(ctx context.Context, tx *loggedTx, key, value string) error {
	_, err := tx.ExecContext(ctx, s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE archive_metadata.value<>excluded.value`), key, value)
	return err
}

func (s *Store) ConfigureConversationPolicy(ctx context.Context, settings conversationpolicy.Settings, now time.Time) (ConversationPolicyRefresh, error) {
	var result ConversationPolicyRefresh
	if err := settings.Validate(); err != nil {
		return result, err
	}
	if now.IsZero() {
		return result, errors.New("policy time must be set")
	}
	settings, raw, err := normalizedConversationPolicySettings(settings)
	if err != nil {
		return result, err
	}
	if writableSnapshot(ctx, s.db.DB) != nil {
		err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false)
		})
		return result, err
	}
	return s.configureConversationPolicyTwoPhase(ctx, settings, raw, now)
}

func (s *Store) configureConversationPolicyTwoPhase(
	ctx context.Context, settings conversationpolicy.Settings, raw string, now time.Time,
) (ConversationPolicyRefresh, error) {
	for attempt := range maxPolicySnapshotAttempts {
		var snap policyRefreshSnapshot
		var oldSettings conversationpolicy.Settings
		var oldRaw, previousAttr, previousFingerprint, fingerprint string
		var selfChanged, changed bool
		var fastReturn bool
		var fastRevision int64
		err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
			var err error
			oldSettings, oldRaw, err = s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			snap.attribution, previousAttr, previousFingerprint, err = s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			fingerprint = previousFingerprint
			if previousAttr != snap.attribution || previousFingerprint == "" {
				fingerprint, err = s.conversationPolicySelfFingerprintWith(ctx, tx)
				if err != nil {
					return err
				}
			}
			selfChanged = previousFingerprint != fingerprint
			changed = oldRaw != raw || selfChanged
			snap.dirtyHints, err = s.loadConversationPolicyDirtyHintsWith(ctx, tx, nil)
			if err != nil {
				return err
			}
			if !changed && len(snap.dirtyHints) == 0 && previousAttr == snap.attribution && previousFingerprint != "" {
				fastReturn = true
				return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&fastRevision)
			}
			if !changed && len(snap.dirtyHints) == 0 {
				return nil
			}
			var targetIDs []int64
			if !changed {
				targetIDs = sortedMapKeys(snap.dirtyHints)
			}
			snap.settings = settings
			snap.settingsRaw = raw
			snap.oldSettings = oldSettings
			snap.hasOldSettings = oldRaw != raw
			return s.preparePolicySnapshotWith(ctx, tx, targetIDs, settings, now, changed, selfChanged, &snap)
		})
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
		if fastReturn {
			return ConversationPolicyRefresh{Revision: fastRevision}, nil
		}

		var result ConversationPolicyRefresh
		err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			_, curOldRaw, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			curAttr, curPrevAttr, curPrevFP, err := s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			if attempt < maxPolicySnapshotAttempts-1 &&
				(curOldRaw != oldRaw || curAttr != snap.attribution || curPrevAttr != previousAttr || curPrevFP != previousFingerprint) {
				return errPolicySnapshotStale
			}
			if curOldRaw != oldRaw || curAttr != snap.attribution || curPrevAttr != previousAttr || curPrevFP != previousFingerprint {
				// Final attempt fallback inside tx if attribution/settings raced repeatedly.
				return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false)
			}
			if !changed && len(snap.dirtyHints) == 0 {
				// Only attribution revision moved with identical self fingerprint.
				curDirty, err := s.loadConversationPolicyDirtyHintsWith(ctx, tx, nil)
				if err != nil {
					return err
				}
				if len(curDirty) > 0 {
					if attempt < maxPolicySnapshotAttempts-1 {
						return errPolicySnapshotStale
					}
					return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false)
				}
				if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", curAttr); err != nil {
					return err
				}
				if selfChanged {
					if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint); err != nil {
						return err
					}
				}
				return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&result.Revision)
			}

			var targetIDs []int64
			if !changed {
				targetIDs = sortedMapKeys(snap.dirtyHints)
			}
			res, err := s.commitPolicySnapshotTx(ctx, tx, targetIDs, settings, now, changed, selfChanged, &snap, attempt < maxPolicySnapshotAttempts-1, false)
			if err != nil {
				return err
			}
			if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", curAttr); err != nil {
				return err
			}
			if selfChanged {
				if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint); err != nil {
					return err
				}
			}
			if changed {
				if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicySettingsKey, raw); err != nil {
					return err
				}
				if selfChanged {
					if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_activity_dirty_revision", curAttr); err != nil {
						return err
					}
					if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano)); err != nil {
						return err
					}
				} else if err = s.rewindConversationPolicyExpiryCheckpointTx(ctx, tx, now); err != nil {
					return err
				}
			}
			result = res
			return nil
		})
		if errors.Is(err, errPolicySnapshotStale) {
			continue
		}
		return result, err
	}
	return ConversationPolicyRefresh{}, errors.New("configure conversation policy: exhausted snapshot retries")
}

// normalizedConversationPolicySettings returns the settings and the exact JSON
// that configuration stores. Override order is not policy state. Copy before
// sorting because callers retain ownership of the slice and its backing array.
func normalizedConversationPolicySettings(settings conversationpolicy.Settings) (conversationpolicy.Settings, string, error) {
	settings.Overrides = slices.Clone(settings.Overrides)
	slices.SortFunc(settings.Overrides, func(a, b conversationpolicy.Override) int {
		return cmp.Or(cmp.Compare(a.SourceType, b.SourceType), cmp.Compare(a.SourceIdentifier, b.SourceIdentifier), cmp.Compare(a.ConversationID, b.ConversationID))
	})
	raw, err := json.Marshal(settings, json.Deterministic(true))
	return settings, string(raw), err
}

// ConversationPolicyRefreshDue reports whether configuring and expiring with
// settings at now could change any policy state. Both steps take the exclusive
// policy lock, which stalls every writer that holds it shared, so the daemon's
// minute loop skips them when nothing is due. The check is conservative: a
// false positive only costs one refresh.
func (s *Store) ConversationPolicyRefreshDue(ctx context.Context, settings conversationpolicy.Settings, now time.Time) (bool, error) {
	if err := settings.Validate(); err != nil {
		return false, err
	}
	if now.IsZero() {
		return false, errors.New("policy time must be set")
	}
	_, raw, err := normalizedConversationPolicySettings(settings)
	if err != nil {
		return false, err
	}
	due := false
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		due, err = s.conversationPolicyRefreshDueTx(ctx, tx, settings, raw, now)
		return err
	})
	return due, err
}

func (s *Store) conversationPolicyRefreshDueTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, raw string, now time.Time) (bool, error) {
	// Configuration recomputes self attribution when either identity revision
	// moved since the last pass, or when no fingerprint was recorded yet.
	// Read all archive_metadata gates together with source/policy presence so
	// archives with no managed chat rooms avoid scanning conversations.
	var stored, attribution, recorded, expiryRaw string
	var fingerprinted, hasDirty, hasSupportedSources, hasPolicyRows bool
	err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(CASE WHEN key='`+conversationPolicySettingsKey+`' THEN value END),''),
		COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
		COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
		COUNT(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN 1 END) > 0,
		COALESCE(MAX(CASE WHEN key='`+conversationPolicyActivityExpiryKey+`' THEN value END),''),
		COUNT(CASE WHEN key LIKE 'conversation_policy_activity_dirty:%' THEN 1 END) > 0,
		EXISTS(SELECT 1 FROM sources WHERE source_type IN ('beeper','slack','slackdump','discord','teams')),
		EXISTS(SELECT 1 FROM conversation_policy)
		FROM archive_metadata`).Scan(&stored, &attribution, &recorded, &fingerprinted, &expiryRaw, &hasDirty, &hasSupportedSources, &hasPolicyRows)
	if err != nil {
		return true, err
	}
	if stored != raw || attribution != recorded || !fingerprinted || expiryRaw == "" || hasDirty {
		return true, nil
	}
	window := time.Duration(settings.ActivityWindowDays) * 24 * time.Hour
	since, err := parseConversationPolicyActivityExpiryCheckpoint(expiryRaw)
	if err != nil {
		return true, err
	}
	// A future expiry checkpoint means the clock moved backward. Re-evaluate
	// so rooms admitted solely by now-future activity cannot stay Full until
	// wall time catches up.
	if since.After(now) {
		return true, nil
	}
	var pending bool
	if hasSupportedSources {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c JOIN sources src ON src.id=c.source_id
			WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
			  AND NOT EXISTS (SELECT 1 FROM conversation_policy p WHERE p.conversation_id=c.id))`).Scan(&pending)
		if err != nil || pending {
			return true, err
		}
	}
	// A configured override applies to any source, including ones without
	// automatic classification, whose rooms may be created without a policy
	// row. Refresh until each override's room carries its tier. A saved CLI
	// override takes precedence, so its room needs no config-driven refresh.
	if len(settings.Overrides) > 0 {
		var clauses []string
		var args []any
		for _, override := range settings.Overrides {
			clauses = append(clauses, `(src.source_type=? AND src.identifier=? AND c.source_conversation_id=? AND NOT EXISTS (
				SELECT 1 FROM conversation_policy p WHERE p.conversation_id=c.id
				  AND (p.effective_tier=? OR COALESCE(p.override_tier,'')<>'')))`)
			args = append(args, override.SourceType, override.SourceIdentifier, override.ConversationID, string(override.Tier))
		}
		err = tx.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM conversations c JOIN sources src ON src.id=c.source_id WHERE `+strings.Join(clauses, " OR ")+`)`), args...).Scan(&pending)
		if err != nil || pending {
			return true, err
		}
	}
	if !hasPolicyRows {
		return false, nil
	}
	// A config override names its room by source identifier and provider
	// conversation ID. If either changes, the override stops matching but the
	// room keeps its old tier. Only overrides set a non-Full tier on rooms
	// without automatic classification, so any such row that no current
	// override explains needs a refresh to return to Full.
	var stale strings.Builder
	stale.WriteString(`SELECT EXISTS(SELECT 1 FROM conversation_policy p
		JOIN conversations c ON c.id=p.conversation_id JOIN sources src ON src.id=c.source_id
		WHERE src.source_type NOT IN ('beeper','slack','slackdump','discord','teams')
		  AND COALESCE(p.override_tier,'')='' AND p.effective_tier<>'full'`)
	var staleArgs []any
	for _, override := range settings.Overrides {
		stale.WriteString(` AND NOT (src.source_type=? AND src.identifier=? AND c.source_conversation_id=? AND p.effective_tier=?)`)
		staleArgs = append(staleArgs, override.SourceType, override.SourceIdentifier, override.ConversationID, string(override.Tier))
	}
	stale.WriteString(`)`)
	if err = tx.QueryRowContext(ctx, s.Rebind(stale.String()), staleArgs...).Scan(&pending); err != nil || pending {
		return true, err
	}
	// A room stops counting as active once its last activity falls behind the
	// window cutoff. Widen the bounds by a second so timestamp precision can
	// only add a refresh, never skip one.
	lower, upper := since.Add(-window).Add(-time.Second).UTC(), now.Add(-window).Add(time.Second).UTC()
	crossed := `SELECT EXISTS(SELECT 1 FROM conversation_policy p WHERE p.last_activity_at >= ? AND p.last_activity_at <= ?)`
	if !s.IsPostgreSQL() {
		crossed = `SELECT EXISTS(SELECT 1 FROM conversation_policy p WHERE julianday(p.last_activity_at) >= julianday(?) AND julianday(p.last_activity_at) <= julianday(?))`
	}
	if err = tx.QueryRowContext(ctx, s.Rebind(crossed), lower, upper).Scan(&pending); err != nil || pending {
		return true, err
	}
	if !hasSupportedSources {
		return false, nil
	}
	// Check tracked future-dated activity markers in archive_metadata (typically
	// empty) instead of scanning messages.
	nextEligible, err := s.loadConversationPolicyActivityNextWith(ctx, tx, nil)
	if err != nil {
		return true, err
	}
	for _, ts := range nextEligible {
		if !ts.After(now) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) readPolicyAttributionMetaWith(ctx context.Context, q contextStatementQuerier) (attribution, previous, previousFingerprint string, err error) {
	err = q.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
		COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
		COALESCE(MAX(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN value END),'')
		FROM archive_metadata`).Scan(&attribution, &previous, &previousFingerprint)
	return attribution, previous, previousFingerprint, err
}

func (s *Store) rewindConversationPolicyExpiryCheckpointTx(ctx context.Context, tx *loggedTx, now time.Time) error {
	// Never advance the expiry checkpoint on a settings-only change (which
	// would skip future-dated signals that just entered the present), but
	// rewind it if it is ahead of the policy time just evaluated so a later
	// due-check still sees activity that ages out between now and that time.
	var expiryRaw string
	err := tx.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), conversationPolicyActivityExpiryKey).Scan(&expiryRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		checkpoint, parseErr := parseConversationPolicyActivityExpiryCheckpoint(expiryRaw)
		if parseErr == nil && checkpoint.After(now) {
			return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
		}
	}
	return nil
}

func (s *Store) configureConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, raw string, now time.Time, result *ConversationPolicyRefresh, forceSelfCheck bool) error {
	oldSettings, old, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	attribution, previous, previousFingerprint, err := s.readPolicyAttributionMetaWith(ctx, tx)
	if err != nil {
		return err
	}
	fingerprint := previousFingerprint
	if forceSelfCheck || previous != attribution || previousFingerprint == "" {
		fingerprint, err = s.conversationPolicySelfFingerprintTx(ctx, tx)
		if err != nil {
			return err
		}
	}
	selfChanged := previousFingerprint != fingerprint
	changed := old != raw || selfChanged
	dirty, err := s.claimConversationPolicyActivityDirtyTx(ctx, tx, nil)
	if err != nil {
		return err
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution); err != nil {
		return err
	}
	if selfChanged {
		if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint); err != nil {
			return err
		}
	}
	if !changed {
		if len(dirty) > 0 {
			*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, conversationPolicyRefreshPlan{
				ids:        sortedMapKeys(dirty),
				dirtyHints: dirty,
			})
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&result.Revision)
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicySettingsKey, raw); err != nil {
		return err
	}
	if selfChanged {
		if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_activity_dirty_revision", attribution); err != nil {
			return err
		}
	}
	*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, conversationPolicyRefreshPlan{
		settingsChanged: true,
		recomputeAll:    selfChanged,
		oldSettings:     oldSettings,
		hasOldSettings:  old != raw,
		dirtyHints:      dirty,
	})
	if err != nil {
		return err
	}
	attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, tx)
	if err != nil {
		return err
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution); err != nil {
		return err
	}
	if selfChanged {
		return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
	}
	return s.rewindConversationPolicyExpiryCheckpointTx(ctx, tx, now)
}

func (s *Store) RefreshConversationPolicy(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	if len(ids) == 0 {
		revision, err := s.ConversationPolicyRevision(ctx)
		return ConversationPolicyRefresh{Revision: revision}, err
	}
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	roomIDs := slices.Clone(ids)
	slices.Sort(roomIDs)
	roomIDs = slices.Compact(roomIDs)
	return s.refreshConversationPolicy(ctx, roomIDs, now)
}

func (s *Store) ExpireConversationPolicy(ctx context.Context, now time.Time) (ConversationPolicyRefresh, error) {
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	return s.refreshConversationPolicy(ctx, nil, now)
}

func (s *Store) refreshConversationPolicy(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	if writableSnapshot(ctx, s.db.DB) != nil {
		var result ConversationPolicyRefresh
		err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			dirty, err := s.claimConversationPolicyActivityDirtyTx(ctx, tx, ids)
			if err != nil {
				return err
			}
			result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, conversationPolicyRefreshPlan{
				ids:        ids,
				dirtyHints: dirty,
			})
			if err != nil {
				return err
			}
			if ids == nil {
				return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
			}
			return nil
		})
		return result, err
	}

	for attempt := range maxPolicySnapshotAttempts {
		var snap policyRefreshSnapshot
		var fastReturn bool
		var fastRevision int64
		var skipReadSnapshot bool

		// On the first attempt of a scoped refresh, inspect without opening a
		// transaction: clean refreshes return with zero transactions, and
		// tier-only or exempt refreshes go straight to a single write
		// transaction without paying an extra read-snapshot transaction.
		if attempt == 0 && ids != nil {
			var err error
			snap.settings, snap.settingsRaw, err = s.conversationPolicySettingsWith(ctx, s.db)
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			snap.attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, s.db)
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			snap.dirtyHints, err = s.loadConversationPolicyDirtyHintsWith(ctx, s.db, ids)
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			needsActivityScan, err := s.planPolicySnapshotWith(ctx, s.db, ids, snap.settings, now, false, false, &snap)
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			if !snap.hasWork {
				if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&fastRevision); err != nil {
					return ConversationPolicyRefresh{}, err
				}
				return ConversationPolicyRefresh{Revision: fastRevision}, nil
			}
			skipReadSnapshot = !needsActivityScan
		}

		if !skipReadSnapshot {
			snap = policyRefreshSnapshot{}
			err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
				var err error
				snap.settings, snap.settingsRaw, err = s.conversationPolicySettingsTx(ctx, tx)
				if err != nil {
					return err
				}
				snap.attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, tx)
				if err != nil {
					return err
				}
				snap.dirtyHints, err = s.loadConversationPolicyDirtyHintsWith(ctx, tx, ids)
				if err != nil {
					return err
				}
				if err = s.preparePolicySnapshotWith(ctx, tx, ids, snap.settings, now, false, false, &snap); err != nil {
					return err
				}
				if ids != nil && !snap.hasWork {
					fastReturn = true
					return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&fastRevision)
				}
				return nil
			})
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			if fastReturn {
				return ConversationPolicyRefresh{Revision: fastRevision}, nil
			}
		}

		var result ConversationPolicyRefresh
		err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			curSettings, curRaw, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			curAttr, _, _, err := s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			if attempt < maxPolicySnapshotAttempts-1 && (curRaw != snap.settingsRaw || curAttr != snap.attribution) {
				return errPolicySnapshotStale
			}
			res, err := s.commitPolicySnapshotTx(ctx, tx, ids, curSettings, now, false, false, &snap, attempt < maxPolicySnapshotAttempts-1, ids == nil)
			if err != nil {
				return err
			}
			if ids == nil {
				if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano)); err != nil {
					return err
				}
			}
			result = res
			return nil
		})
		if errors.Is(err, errPolicySnapshotStale) {
			continue
		}
		return result, err
	}
	return ConversationPolicyRefresh{}, errors.New("refresh conversation policy: exhausted snapshot retries")
}

type candidateActivityAction uint8

const (
	candidateActivityKeep candidateActivityAction = iota
	candidateActivityDefer
	candidateActivityIncremental
	candidateActivityFull
)

type policyRefreshSnapshot struct {
	settings       conversationpolicy.Settings
	settingsRaw    string
	oldSettings    conversationpolicy.Settings
	hasOldSettings bool
	attribution    string
	dirtyHints     map[int64]conversationPolicyDirtyHint
	nextEligible   map[int64]time.Time
	deferred       map[int64]bool
	actions        map[int64]candidateActivityAction
	precomputed    map[int64]conversationPolicyActivityResult
	rooms          map[int64]conversationPolicyActivityRoom
	hasWork        bool
}

func (s *Store) planPolicySnapshotWith(
	ctx context.Context,
	q accountIdentityQuerier,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
) (bool, error) {
	_, _, err := s.planPolicySnapshotRoomsWith(ctx, q, ids, settings, now, settingsChanged, recomputeAll, snap)
	if err != nil {
		return false, err
	}
	return len(snap.rooms) > 0, nil
}

func (s *Store) planPolicySnapshotRoomsWith(
	ctx context.Context,
	q accountIdentityQuerier,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
) ([]conversationPolicyActivityRoom, map[int64]conversationPolicyCandidate, error) {
	var err error
	snap.nextEligible, err = s.loadConversationPolicyActivityNextWith(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	snap.deferred, err = s.loadConversationPolicyActivityDeferredWith(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, q, settings, ids)
	if err != nil {
		return nil, nil, err
	}
	plan := conversationPolicyRefreshPlan{
		ids:             ids,
		settingsChanged: settingsChanged,
		recomputeAll:    recomputeAll,
		oldSettings:     snap.oldSettings,
		hasOldSettings:  snap.hasOldSettings,
		dirtyHints:      snap.dirtyHints,
		nextEligible:    snap.nextEligible,
		deferred:        snap.deferred,
	}
	snap.actions = make(map[int64]candidateActivityAction, len(candidates))
	snap.rooms = make(map[int64]conversationPolicyActivityRoom)
	var activityRooms []conversationPolicyActivityRoom
	candidateByID := make(map[int64]conversationPolicyCandidate, len(candidates))
	snap.hasWork = len(snap.dirtyHints) > 0 || settingsChanged
	for _, c := range candidates {
		id := c.row.ConversationID
		candidateByID[id] = c
		action := planCandidateActivity(c, settings, now, plan)
		snap.actions[id] = action
		switch action {
		case candidateActivityDefer:
			snap.hasWork = true
		case candidateActivityFull:
			snap.hasWork = true
			room := c.activityRoom()
			snap.rooms[id] = room
			activityRooms = append(activityRooms, room)
		case candidateActivityIncremental:
			snap.hasWork = true
			room := c.activityRoom()
			room.messageIDs = snap.dirtyHints[id].messageIDs
			snap.rooms[id] = c.activityRoom()
			activityRooms = append(activityRooms, room)
		default:
			if !snap.hasWork {
				tier, override, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
				if evalErr != nil {
					return nil, nil, evalErr
				}
				if c.old != string(tier) && (c.old != "" || conversationpolicy.Supported(c.row.SourceType) || override != "") {
					snap.hasWork = true
				}
			}
		}
	}
	return activityRooms, candidateByID, nil
}

func (s *Store) preparePolicySnapshotWith(
	ctx context.Context,
	q accountIdentityQuerier,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
) error {
	activityRooms, candidateByID, err := s.planPolicySnapshotRoomsWith(ctx, q, ids, settings, now, settingsChanged, recomputeAll, snap)
	if err != nil || len(activityRooms) == 0 {
		return err
	}
	computed, err := s.computeConversationActivitiesWith(ctx, q, activityRooms, now)
	if err != nil {
		return err
	}
	snap.precomputed = make(map[int64]conversationPolicyActivityResult, len(activityRooms))
	for _, room := range activityRooms {
		id := room.id
		res := computed[id]
		if snap.actions[id] == candidateActivityIncremental {
			base := conversationPolicyActivityResult{
				latest:       candidateByID[id].row.LastActivity,
				nextEligible: snap.nextEligible[id],
			}
			res = mergeActivityResult(base, res)
		}
		snap.precomputed[id] = res
	}
	return nil
}

func (s *Store) commitPolicySnapshotTx(
	ctx context.Context,
	tx *loggedTx,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
	allowRetry, skipContendedRooms bool,
) (ConversationPolicyRefresh, error) {
	curDirty, err := s.loadConversationPolicyDirtyHintsWith(ctx, tx, ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	curNext, err := s.loadConversationPolicyActivityNextWith(ctx, tx, ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	curDeferred, err := s.loadConversationPolicyActivityDeferredWith(ctx, tx, ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	curPlan := conversationPolicyRefreshPlan{
		ids:             ids,
		settingsChanged: settingsChanged,
		recomputeAll:    recomputeAll,
		oldSettings:     snap.oldSettings,
		hasOldSettings:  snap.hasOldSettings,
		dirtyHints:      curDirty,
		nextEligible:    curNext,
		deferred:        curDeferred,
	}

	// Verify which rooms have valid precomputed Phase 1 activity and which dirty
	// hints match our snapshot.
	expectedTokens := make(map[int64]string, len(curDirty))
	validPrecomputed := make(map[int64]conversationPolicyActivityResult, len(snap.precomputed))
	skippedActivity := make(map[int64]bool)
	var fallbackRooms []conversationPolicyActivityRoom
	fallbackActions := make(map[int64]candidateActivityAction)
	candidateByID := make(map[int64]conversationPolicyCandidate, len(candidates))

	for _, c := range candidates {
		id := c.row.ConversationID
		candidateByID[id] = c
		curHint := curDirty[id]
		snapHint := snap.dirtyHints[id]
		hintDrifted := curHint.raw != snapHint.raw
		curAction := planCandidateActivity(c, settings, now, curPlan)

		if curAction == candidateActivityFull || curAction == candidateActivityIncremental {
			snapAction := snap.actions[id]
			_, hasPre := snap.precomputed[id]
			roomSame := sameActivityRoom(snap.rooms[id], c.activityRoom())
			metaSame := !hintDrifted && curNext[id].Equal(snap.nextEligible[id]) && curDeferred[id] == snap.deferred[id]
			actionCompatible := snapAction == curAction || snapAction == candidateActivityFull
			if hasPre && roomSame && metaSame && actionCompatible {
				validPrecomputed[id] = snap.precomputed[id]
				if curHint.raw != "" {
					expectedTokens[id] = curHint.raw
				}
				continue
			}
			if allowRetry {
				return ConversationPolicyRefresh{}, errPolicySnapshotStale
			}
			if skipContendedRooms && hintDrifted && curHint.raw != "" {
				// Leave the fresh dirty key for the next refresh rather than
				// holding the exclusive lock across a contended room scan.
				skippedActivity[id] = true
				continue
			}
			room := c.activityRoom()
			if curAction == candidateActivityIncremental {
				room.messageIDs = curHint.messageIDs
			}
			fallbackRooms = append(fallbackRooms, room)
			fallbackActions[id] = curAction
			if curHint.raw != "" {
				expectedTokens[id] = curHint.raw
			}
			continue
		}

		if hintDrifted && curHint.raw != "" {
			if allowRetry {
				return ConversationPolicyRefresh{}, errPolicySnapshotStale
			}
			if skipContendedRooms {
				skippedActivity[id] = true
				continue
			}
		}
		if curHint.raw != "" {
			expectedTokens[id] = curHint.raw
		}
	}

	// Claim any dirty keys whose conversation row was deleted before commit.
	for id, hint := range curDirty {
		if _, exists := candidateByID[id]; !exists {
			expectedTokens[id] = hint.raw
		}
	}

	claimed, err := s.claimConversationPolicyDirtyTokensTx(ctx, tx, expectedTokens)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	for id := range expectedTokens {
		if !claimed[id] {
			// An unfenced concurrent writer rotated this room's dirty token
			// between SELECT and DELETE. Its newer token survived in
			// archive_metadata; skip publishing stale activity for this room.
			skippedActivity[id] = true
			delete(validPrecomputed, id)
		}
	}

	if len(fallbackRooms) > 0 {
		// Drop any fallback room whose dirty token was concurrently rotated.
		filtered := fallbackRooms[:0]
		for _, room := range fallbackRooms {
			if !skippedActivity[room.id] {
				filtered = append(filtered, room)
			}
		}
		if len(filtered) > 0 {
			computed, err := s.computeConversationActivitiesWith(ctx, tx, filtered, now)
			if err != nil {
				return ConversationPolicyRefresh{}, err
			}
			for _, room := range filtered {
				res := computed[room.id]
				if fallbackActions[room.id] == candidateActivityIncremental {
					base := conversationPolicyActivityResult{
						latest:       candidateByID[room.id].row.LastActivity,
						nextEligible: curNext[room.id],
					}
					res = mergeActivityResult(base, res)
				}
				validPrecomputed[room.id] = res
			}
		}
	}

	return s.applyConversationPolicyCandidatesTx(ctx, tx, settings, now, candidates, curPlan, validPrecomputed, skippedActivity)
}

type conversationPolicyRefreshPlan struct {
	ids             []int64
	settingsChanged bool
	recomputeAll    bool
	oldSettings     conversationpolicy.Settings
	hasOldSettings  bool
	dirtyHints      map[int64]conversationPolicyDirtyHint
	nextEligible    map[int64]time.Time
	deferred        map[int64]bool
}

type conversationPolicyCandidate struct {
	row              ConversationPolicy
	old              string
	conversationType string
	metadata         string
	routeFailure     string
	savedActivity    nullableTimestamp
}

func (c conversationPolicyCandidate) activityRoom() conversationPolicyActivityRoom {
	return conversationPolicyActivityRoom{
		id:               c.row.ConversationID,
		sourceID:         c.row.SourceID,
		sourceType:       c.row.SourceType,
		identifier:       c.row.SourceIdentifier,
		providerID:       c.row.ProviderID,
		conversationType: c.conversationType,
		metadata:         c.metadata,
		failure:          c.routeFailure,
	}
}

func conversationPolicyOverrideFor(c conversationPolicyCandidate, settings conversationpolicy.Settings) conversationpolicy.Tier {
	if c.row.Override != "" {
		return c.row.Override
	}
	for _, o := range settings.Overrides {
		if o.SourceType == c.row.SourceType && o.SourceIdentifier == c.row.SourceIdentifier && o.ConversationID == c.row.ProviderID {
			return o.Tier
		}
	}
	return ""
}

// conversationPolicyTierDependsOnActivity reports whether last_activity_at can
// change a room's effective tier under settings.
func conversationPolicyTierDependsOnActivity(c conversationPolicyCandidate, settings conversationpolicy.Settings) bool {
	if !conversationpolicy.Supported(c.row.SourceType) {
		return false
	}
	if conversationPolicyOverrideFor(c, settings) != "" {
		return false
	}
	limit := settings.MaxParticipants[c.row.SourceType]
	if limit == 0 {
		return false
	}
	return !c.row.KnownSize || c.row.Participants > limit
}

func planCandidateActivity(
	c conversationPolicyCandidate,
	settings conversationpolicy.Settings,
	now time.Time,
	plan conversationPolicyRefreshPlan,
) candidateActivityAction {
	if !conversationpolicy.Supported(c.row.SourceType) {
		return candidateActivityKeep
	}
	id := c.row.ConversationID
	hint := plan.dirtyHints[id]
	next := plan.nextEligible[id]
	nextDue := !next.IsZero() && !next.After(now)
	clockBackward := c.old != "" && !c.row.LastActivity.IsZero() && c.row.LastActivity.After(now)
	deferred := plan.deferred[id]

	if !conversationPolicyTierDependsOnActivity(c, settings) {
		if plan.recomputeAll ||
			hint.kind >= conversationPolicyDirtyIncremental ||
			c.old == "" ||
			nextDue ||
			clockBackward ||
			!c.row.LastActivity.IsZero() ||
			!next.IsZero() {
			return candidateActivityDefer
		}
		return candidateActivityKeep
	}

	newlyDependent := plan.hasOldSettings && !conversationPolicyTierDependsOnActivity(c, plan.oldSettings)
	if plan.recomputeAll ||
		hint.kind == conversationPolicyDirtyFull ||
		deferred ||
		newlyDependent ||
		(c.old == "" && (plan.settingsChanged || plan.ids != nil || hint.kind >= conversationPolicyDirtyIncremental)) ||
		clockBackward ||
		nextDue {
		return candidateActivityFull
	}
	if hint.kind == conversationPolicyDirtyIncremental {
		return candidateActivityIncremental
	}
	return candidateActivityKeep
}

func evaluateConversationPolicyCandidate(c conversationPolicyCandidate, settings conversationpolicy.Settings, now time.Time) (conversationpolicy.Tier, conversationpolicy.Tier, error) {
	tier := conversationpolicy.Full
	override := conversationPolicyOverrideFor(c, settings)
	if conversationpolicy.Supported(c.row.SourceType) {
		var err error
		tier, err = conversationpolicy.Evaluate(conversationpolicy.Input{
			Participants:    c.row.Participants,
			KnownSize:       c.row.KnownSize,
			LastActivity:    c.row.LastActivity,
			MaxParticipants: settings.MaxParticipants[c.row.SourceType],
			ActivityWindow:  time.Duration(settings.ActivityWindowDays) * 24 * time.Hour,
			Now:             now,
			Override:        override,
		})
		if err != nil {
			return "", override, err
		}
	} else if override != "" {
		tier = override
	}
	return tier, override, nil
}

func (s *Store) loadConversationPolicyCandidatesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	settings conversationpolicy.Settings,
	ids []int64,
) ([]conversationPolicyCandidate, error) {
	if ids != nil && len(ids) == 0 {
		return nil, nil
	}
	var candidates []conversationPolicyCandidate
	queryCandidates := func(roomIDs []int64) error {
		var filter string
		var args []any
		if ids != nil {
			marks, bindIDs := sortedIDPlaceholders(roomIDs)
			if len(bindIDs) == 0 {
				return nil
			}
			filter = " WHERE c.id IN (" + marks + ")"
			args = bindIDs
		} else {
			// Select managed room IDs before joining their details. Combining
			// source types and saved tiers in one OR makes PostgreSQL visit
			// every email thread, even when none has policy state.
			// Keep prior cold exceptions discoverable after config removal.
			var filterBuilder strings.Builder
			filterBuilder.WriteString(` WHERE c.id IN (
				SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
				WHERE owner.source_type IN ('beeper','slack','slackdump','discord','teams')
				UNION SELECT conversation_id FROM conversation_policy WHERE COALESCE(override_tier,'')<>'' OR effective_tier='cold'`)
			for _, override := range settings.Overrides {
				filterBuilder.WriteString(` UNION SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
					WHERE owner.source_type=? AND owner.identifier=? AND managed.source_conversation_id=?`)
				args = append(args, override.SourceType, override.SourceIdentifier, override.ConversationID)
			}
			filterBuilder.WriteByte(')')
			filter = filterBuilder.String()
		}
		rows, err := q.QueryContext(ctx, s.Rebind(`SELECT c.id,c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(c.participant_count,0),(SELECT COUNT(DISTINCT cp.participant_id) FROM conversation_participants cp WHERE cp.conversation_id=c.id),COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(srf.failure,''),COALESCE(p.effective_tier,''),COALESCE(p.override_tier,''),p.last_activity_at FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN conversation_policy p ON p.conversation_id=c.id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id`+filter+` ORDER BY c.id`), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c conversationPolicyCandidate
			var observed int
			if err := rows.Scan(&c.row.ConversationID, &c.row.SourceID, &c.row.SourceType, &c.row.SourceIdentifier, &c.row.ProviderID, &c.conversationType, &c.row.Participants, &observed, &c.metadata, &c.routeFailure, &c.old, &c.row.Override, &c.savedActivity); err != nil {
				_ = rows.Close()
				return err
			}
			record := decodeMembershipRecord(c.metadata)
			c.row.KnownSize = record.counted && !record.unknown && !record.repairPending && record.memberCount >= 0
			c.row.Participants = max(0, attachmentPolicyParticipantCount(c.row.SourceType, max(c.row.Participants, observed), c.metadata))
			if c.savedActivity.Valid {
				c.row.LastActivity = c.savedActivity.Time
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		return rows.Close()
	}
	if ids == nil {
		if err := queryCandidates(nil); err != nil {
			return nil, err
		}
		return candidates, nil
	}
	roomIDs := slices.Clone(ids)
	slices.Sort(roomIDs)
	roomIDs = slices.Compact(roomIDs)
	for start := 0; start < len(roomIDs); start += conversationPolicyRoomBatchSize {
		end := min(start+conversationPolicyRoomBatchSize, len(roomIDs))
		if err := queryCandidates(roomIDs[start:end]); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

// refreshConversationPolicyTx always queries the unscoped archive; plan.ids
// narrows explicit refresh work only. Nil is private whole-archive maintenance.
func (s *Store) refreshConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, now time.Time, plan conversationPolicyRefreshPlan) (ConversationPolicyRefresh, error) {
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	var err error
	if plan.nextEligible == nil {
		plan.nextEligible, err = s.loadConversationPolicyActivityNextWith(ctx, tx, plan.ids)
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
	}
	if plan.deferred == nil {
		plan.deferred, err = s.loadConversationPolicyActivityDeferredWith(ctx, tx, plan.ids)
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, plan.ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	var activityRooms []conversationPolicyActivityRoom
	actions := make(map[int64]candidateActivityAction, len(candidates))
	candidateByID := make(map[int64]conversationPolicyCandidate, len(candidates))
	for _, c := range candidates {
		id := c.row.ConversationID
		candidateByID[id] = c
		action := planCandidateActivity(c, settings, now, plan)
		actions[id] = action
		switch action {
		case candidateActivityKeep, candidateActivityDefer:
		case candidateActivityFull:
			activityRooms = append(activityRooms, c.activityRoom())
		case candidateActivityIncremental:
			room := c.activityRoom()
			room.messageIDs = plan.dirtyHints[id].messageIDs
			activityRooms = append(activityRooms, room)
		}
	}
	var activityResults map[int64]conversationPolicyActivityResult
	if len(activityRooms) > 0 {
		computed, err := s.computeConversationActivitiesWith(ctx, tx, activityRooms, now)
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
		activityResults = make(map[int64]conversationPolicyActivityResult, len(activityRooms))
		for _, room := range activityRooms {
			id := room.id
			res := computed[id]
			if actions[id] == candidateActivityIncremental {
				base := conversationPolicyActivityResult{
					latest:       candidateByID[id].row.LastActivity,
					nextEligible: plan.nextEligible[id],
				}
				res = mergeActivityResult(base, res)
			}
			activityResults[id] = res
		}
	}
	return s.applyConversationPolicyCandidatesTx(ctx, tx, settings, now, candidates, plan, activityResults, nil)
}

func (s *Store) applyConversationPolicyCandidatesTx(
	ctx context.Context,
	tx *loggedTx,
	settings conversationpolicy.Settings,
	now time.Time,
	candidates []conversationPolicyCandidate,
	plan conversationPolicyRefreshPlan,
	activityResults map[int64]conversationPolicyActivityResult,
	skippedActivity map[int64]bool,
) (ConversationPolicyRefresh, error) {
	result := ConversationPolicyRefresh{}
	for _, c := range candidates {
		id := c.row.ConversationID
		action := planCandidateActivity(c, settings, now, plan)
		activityChanged := false

		if !skippedActivity[id] {
			switch action {
			case candidateActivityKeep:
			case candidateActivityDefer:
				if !plan.deferred[id] {
					if err := s.setConversationPolicyActivityDeferredTx(ctx, tx, id, true); err != nil {
						return result, err
					}
				}
				if !plan.nextEligible[id].IsZero() {
					if err := s.setConversationPolicyActivityNextTx(ctx, tx, id, time.Time{}); err != nil {
						return result, err
					}
				}
				if !c.row.LastActivity.IsZero() {
					c.row.LastActivity = time.Time{}
					activityChanged = true
				}
			case candidateActivityFull, candidateActivityIncremental:
				if res, ok := activityResults[id]; ok {
					activityChanged = !conversationActivityUnchanged(c.savedActivity, res.latest)
					c.row.LastActivity = res.latest
					if plan.deferred[id] {
						if err := s.setConversationPolicyActivityDeferredTx(ctx, tx, id, false); err != nil {
							return result, err
						}
					}
					if !plan.nextEligible[id].Equal(res.nextEligible) {
						if err := s.setConversationPolicyActivityNextTx(ctx, tx, id, res.nextEligible); err != nil {
							return result, err
						}
					}
				}
			}
		}

		tier, override, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
		if evalErr != nil {
			return result, evalErr
		}
		tierChanged := c.old != string(tier) && (c.old != "" || conversationpolicy.Supported(c.row.SourceType) || override != "")
		if !tierChanged {
			if c.old != "" && activityChanged {
				var activity any
				if !c.row.LastActivity.IsZero() {
					activity = c.row.LastActivity
				}
				if _, err := tx.ExecContext(ctx, `UPDATE conversation_policy SET last_activity_at=? WHERE conversation_id=?`, activity, id); err != nil {
					return result, err
				}
			}
			continue
		}
		var err error
		if c.old == "" || activityChanged {
			var activity any
			if !c.row.LastActivity.IsZero() {
				activity = c.row.LastActivity
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id,effective_tier,last_activity_at) VALUES(?,?,?) ON CONFLICT(conversation_id) DO UPDATE SET effective_tier=excluded.effective_tier, last_activity_at=excluded.last_activity_at`, id, tier, activity)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE conversation_policy SET effective_tier=? WHERE conversation_id=?`, tier, id)
		}
		if err != nil {
			return result, err
		}
		if err := s.enqueueConversationActivityProjectionTx(ctx, tx, id); err != nil {
			return result, fmt.Errorf("queue activity for policy conversation %d: %w", id, err)
		}
		result.ChangedConversationIDs = append(result.ChangedConversationIDs, id)
	}
	if plan.settingsChanged || len(result.ChangedConversationIDs) > 0 {
		if err := s.bumpConversationPolicyRevision(ctx, tx); err != nil {
			return result, err
		}
		if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
			return result, err
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_contact_state SET dirty_at=COALESCE(dirty_at,%s) WHERE dirty_at IS NULL`, s.dialect.Now())); err != nil {
			return result, err
		}
		// Rows that were already dirty are not rewritten, so their update
		// trigger does not queue a Directory refresh. Queue it directly: the
		// Directory's eligible-contact fallback must see every demotion.
		if s.withoutSyncScope().directoryProjectionReady {
			if _, err := tx.ExecContext(ctx, `INSERT INTO directory_projection_dirty(person_id)
				SELECT person_id FROM person_contact_state WHERE dirty_at IS NOT NULL
				ON CONFLICT(person_id) DO NOTHING`); err != nil {
				return result, err
			}
		}
	}
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&result.Revision)
	return result, err
}

func sameActivityRoom(a, b conversationPolicyActivityRoom) bool {
	return a.id == b.id &&
		a.sourceID == b.sourceID &&
		a.sourceType == b.sourceType &&
		a.identifier == b.identifier &&
		a.providerID == b.providerID &&
		a.conversationType == b.conversationType &&
		a.metadata == b.metadata &&
		a.failure == b.failure
}

func sortedMapKeys[V any](m map[int64]V) []int64 {
	keys := make([]int64, 0, len(m))
	for k := range maps.Keys(m) {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
