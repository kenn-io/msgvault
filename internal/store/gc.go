package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// managedDraftRetainedMessageSQL identifies message rows still owned by a
// managed draft. Ordinary archive GC must leave current content and an
// interrupted operation's original content available for local reads.
const managedDraftRetainedMessageSQL = `EXISTS (
		SELECT 1 FROM imap_drafts draft_owner
		WHERE draft_owner.current_message_id = messages.id
		   OR draft_owner.pending_original_message_id = messages.id
	) OR EXISTS (
		SELECT 1 FROM gmail_drafts draft_owner
		WHERE draft_owner.current_message_id = messages.id
		   OR draft_owner.pending_original_message_id = messages.id
	)`

// gcBaseTargetSQL matches every source-deleted row eligible for archive GC.
const gcBaseTargetSQL = `deleted_from_source_at IS NOT NULL AND NOT (` + managedDraftRetainedMessageSQL + `)`

// ErrGCUnsupported is returned before mutation when archive GC is requested
// against PostgreSQL. PostgreSQL retention and compaction require an
// operator-managed backup and VACUUM policy outside this SQLite command.
var ErrGCUnsupported = errors.New("msgvault gc is SQLite-only")

// GCFilter restricts archive GC to matching source-deleted messages.
// An empty filter targets every GC-eligible source-deleted message.
type GCFilter struct {
	Labels []string
}

// GCPlan records both the destructive target and the adjacent populations that
// must be retained. SourceDeleted is the only delete authority; deleted_at is
// the reversible dedup/hide marker and never makes a row purgeable here.
type GCPlan struct {
	Labels                []string `json:"labels,omitempty"`
	SourceDeleted         int64    `json:"source_deleted"`
	SourceDeletedRetained int64    `json:"source_deleted_retained,omitempty"`
	DedupHiddenRetained   int64    `json:"dedup_hidden_retained"`
	SourceDeletedIDs      []int64  `json:"-"`
}

// NormalizeGCLabels validates, deduplicates (case-insensitively), and sorts
// label names for GC filtering. Names keep their surrounding spaces because
// stored label names do. Blank entries return an error so an invalid flag
// never widens a filtered purge into an unfiltered one.
func NormalizeGCLabels(labels []string) ([]string, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(labels))
	normalized := make([]string, 0, len(labels))
	for _, label := range labels {
		if strings.TrimSpace(label) == "" {
			return nil, errors.New("GC label filter must not be empty")
		}
		key := strings.ToLower(label)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, label)
	}
	slices.SortFunc(normalized, func(a, b string) int {
		return cmp.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	return normalized, nil
}

func gcLabelPredicate(dialect Dialect, labels []string) (predicate string, args []any, normalized []string, err error) {
	normalized, err = NormalizeGCLabels(labels)
	if err != nil {
		return "", nil, nil, err
	}
	if len(normalized) == 0 {
		return "", nil, nil, nil
	}
	placeholders := make([]string, len(normalized))
	args = make([]any, len(normalized))
	for i, label := range normalized {
		placeholders[i] = "?"
		args[i] = strings.ToLower(label)
	}
	lowerName := "LOWER(gc_l.name)"
	if dialect != nil {
		lowerName = dialect.UnicodeLowerExpression("gc_l.name")
	}
	predicate = `EXISTS (
		SELECT 1
		FROM message_labels gc_ml
		JOIN labels gc_l ON gc_l.id = gc_ml.label_id
		WHERE gc_ml.message_id = messages.id
		  AND ` + lowerName + ` IN (` + strings.Join(placeholders, ", ") + `)
	)`
	return predicate, args, normalized, nil
}

func gcTargetPredicate(dialect Dialect, labels []string) (targetSQL, labelSQL string, args []any, normalized []string, err error) {
	labelSQL, args, normalized, err = gcLabelPredicate(dialect, labels)
	if err != nil {
		return "", "", nil, nil, err
	}
	if labelSQL == "" {
		return gcBaseTargetSQL, "", nil, nil, nil
	}
	return gcBaseTargetSQL + ` AND ` + labelSQL, labelSQL, args, normalized, nil
}

// PlanGCContext counts the rows GC would purge and the adjacent rows it will
// explicitly leave in the archive.
func (s *Store) PlanGCContext(ctx context.Context, filter GCFilter) (GCPlan, error) {
	if s.IsPostgreSQL() {
		return GCPlan{}, ErrGCUnsupported
	}
	return s.planGCWith(boundQuerier{ctx: ctx, q: s.db}, filter)
}

func (s *Store) planGCWith(q querier, filter GCFilter) (GCPlan, error) {
	targetSQL, labelSQL, targetArgs, normalized, err := gcTargetPredicate(s.dialect, filter.Labels)
	if err != nil {
		return GCPlan{}, err
	}
	plan := GCPlan{Labels: normalized}
	retainedExpr := "0"
	countArgs := targetArgs
	if labelSQL != "" {
		retainedExpr = `COUNT(*) FILTER (WHERE ` + gcBaseTargetSQL + ` AND NOT (` + labelSQL + `))`
		countArgs = make([]any, 0, len(targetArgs)*2)
		countArgs = append(countArgs, targetArgs...)
		countArgs = append(countArgs, targetArgs...)
	}
	if err := q.QueryRow(`
		SELECT
			COUNT(*) FILTER (WHERE `+targetSQL+`),
			`+retainedExpr+`,
			COUNT(*) FILTER (
				WHERE deleted_at IS NOT NULL
				  AND deleted_from_source_at IS NULL
			)
		FROM messages
	`, countArgs...).Scan(&plan.SourceDeleted, &plan.SourceDeletedRetained, &plan.DedupHiddenRetained); err != nil {
		return GCPlan{}, fmt.Errorf("plan archive GC: %w", err)
	}
	ids, err := commaSeparatedIDs(q, `
		SELECT COALESCE(GROUP_CONCAT(id, ','), '')
		FROM (
			SELECT id FROM messages
			WHERE `+targetSQL+`
			ORDER BY id
		)
	`, targetArgs...)
	if err != nil {
		return GCPlan{}, fmt.Errorf("plan archive GC message IDs: %w", err)
	}
	plan.SourceDeletedIDs = ids
	return plan, nil
}

func commaSeparatedIDs(q querier, query string, args ...any) ([]int64, error) {
	var encoded string
	if err := q.QueryRow(query, args...).Scan(&encoded); err != nil {
		return nil, err
	}
	if encoded == "" {
		return []int64{}, nil
	}
	parts := strings.Split(encoded, ",")
	ids := make([]int64, len(parts))
	for i, part := range parts {
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse ID %q: %w", part, err)
		}
		ids[i] = id
	}
	return ids, nil
}

func equalGCPlans(a, b GCPlan) bool {
	return slices.Equal(a.Labels, b.Labels) &&
		a.SourceDeleted == b.SourceDeleted &&
		a.SourceDeletedRetained == b.SourceDeletedRetained &&
		a.DedupHiddenRetained == b.DedupHiddenRetained &&
		slices.Equal(a.SourceDeletedIDs, b.SourceDeletedIDs)
}

// ExecuteGCContext permanently removes source-deleted rows matching expected.
// The expected plan is rechecked inside the deletion transaction so a
// confirmation cannot authorize a population that changed while the operator
// was reading it.
func (s *Store) ExecuteGCContext(
	ctx context.Context,
	expected GCPlan,
) (int64, error) {
	if s.IsPostgreSQL() {
		return 0, ErrGCUnsupported
	}
	targetSQL, _, targetArgs, normalizedLabels, err := gcTargetPredicate(s.dialect, expected.Labels)
	if err != nil {
		return 0, err
	}
	expected.Labels = normalizedLabels

	var deleted int64
	var evidence []int64
	err = s.runMaintenance(withSQLiteWriter(ctx), func(ctx context.Context, tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		actual, err := s.planGCWith(q, GCFilter{Labels: normalizedLabels})
		if err != nil {
			return err
		}
		if !equalGCPlans(actual, expected) {
			return fmt.Errorf(
				"GC plan changed after confirmation: expected %+v, found %+v",
				expected,
				actual,
			)
		}
		deleted, err = s.purgeMessagesTx(ctx, tx, targetSQL, targetArgs, expected.SourceDeleted, &evidence)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.refreshRemovedSourceEvidence(context.WithoutCancel(ctx), evidence)
	return deleted, nil
}

// VacuumContext compacts a SQLite archive after committed GC. VACUUM cannot
// run in a transaction, so it uses one dedicated pooled connection and lets
// SQLite acquire its required exclusive database lock for the statement.
func (s *Store) VacuumContext(ctx context.Context) error {
	if s.IsPostgreSQL() {
		return ErrGCUnsupported
	}
	conn, err := s.DB().Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire SQLite connection for VACUUM: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "VACUUM"); err != nil {
		return fmt.Errorf("vacuum SQLite archive: %w", err)
	}
	return nil
}
