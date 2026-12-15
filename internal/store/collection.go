package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Collection is a named grouping of sources that should be treated as
// a single logical archive.
type Collection struct {
	ID          int64
	Name        string
	Description string
	CreatedAt   time.Time
}

// CollectionWithSources bundles a Collection with its member source
// IDs and a message-count aggregate.
type CollectionWithSources struct {
	Collection

	SourceIDs          []int64
	MessageCount       int64
	SourceDeletedCount int64
}

// DefaultCollectionName is the always-present collection that mirrors
// every source. It is auto-managed by EnsureDefaultCollection on every
// schema init, so explicit add/remove/delete operations against it are
// rejected; the next CLI invocation would silently revert any change.
const DefaultCollectionName = "All"

var ErrCollectionNameRequired = errors.New("collection name is required")

// ErrCollectionNotFound is returned when a collection lookup has no hits.
var ErrCollectionNotFound = errors.New("collection not found")

// ErrCollectionExists is returned when creating a collection with a name
// that already exists.
var ErrCollectionExists = errors.New("collection already exists")

// ErrCollectionImmutable is returned when an explicit mutation is
// attempted against the auto-managed default collection.
var ErrCollectionImmutable = errors.New(
	`cannot modify the auto-managed "All" collection`,
)

// EnsureDefaultCollection creates the auto-managed default collection
// if it doesn't exist and adds all current sources to it. Safe to call
// on every schema init. Mutations to this collection are rejected by
// AddSourcesToCollection / RemoveSourcesFromCollection / DeleteCollection
// so users don't get a silent revert on the next CLI invocation.
//
// Concurrency: the create step uses INSERT OR IGNORE (dialect-rewritten
// for PostgreSQL via dialect.InsertOrIgnore) followed by an unconditional
// SELECT, so two processes calling this at the same time both succeed —
// the second insert is ignored, both selects return the same row id.
// Earlier this used SELECT-then-INSERT, which raced when a CLI command
// and `serve` both initialised the schema simultaneously.
func (s *Store) EnsureDefaultCollection() error {
	return s.EnsureDefaultCollectionContext(context.Background())
}

// EnsureDefaultCollectionContext is the context-aware form of
// EnsureDefaultCollection. InitSchemaContext uses it so its last step is
// interruptible like the rest: on PostgreSQL these statements queue behind any
// conflicting lock on collections or collection_sources.
func (s *Store) EnsureDefaultCollectionContext(ctx context.Context) error {
	if _, err := s.db.ExecContext(
		ctx,
		s.dialect.InsertOrIgnore(
			`INSERT OR IGNORE INTO collections (name, description)
			 VALUES (?, 'All accounts')`,
		),
		DefaultCollectionName,
	); err != nil {
		return fmt.Errorf("create default collection: %w", err)
	}

	var id int64
	if err := s.db.QueryRowContext(
		ctx,
		`SELECT id FROM collections WHERE name = ?`, DefaultCollectionName,
	).Scan(&id); err != nil {
		return fmt.Errorf("look up default collection id: %w", err)
	}

	// Add all sources not already in it.
	if _, err := s.db.ExecContext(
		ctx,
		s.dialect.InsertOrIgnore(
			`INSERT OR IGNORE INTO collection_sources (collection_id, source_id)
			 SELECT ?, id FROM sources`,
		),
		id,
	); err != nil {
		return fmt.Errorf("seed default collection membership: %w", err)
	}
	return nil
}

// CreateCollection inserts a new collection with the given name,
// description, and member source IDs.
func (s *Store) CreateCollection(
	name, description string, sourceIDs []int64,
) (*Collection, error) {
	return s.CreateCollectionContext(context.Background(), name, description, sourceIDs)
}

// CreateCollectionContext is the request-aware form of CreateCollection.
func (s *Store) CreateCollectionContext(
	ctx context.Context,
	name, description string,
	sourceIDs []int64,
) (*Collection, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, ErrCollectionNameRequired
	}
	if name == DefaultCollectionName {
		// Mirror the AddSourcesToCollection / RemoveSourcesFromCollection
		// / DeleteCollection guards: the default collection is auto-
		// managed by EnsureDefaultCollection. A manual create of "All"
		// would have raced the auto-create; rejecting up front gives
		// the consistent error surface as the rest of the collection
		// surface.
		return nil, ErrCollectionImmutable
	}
	if len(sourceIDs) == 0 {
		return nil, fmt.Errorf(
			"collection %q needs at least one source", name,
		)
	}

	unique := uniqueInt64s(sourceIDs)
	if err := s.validateSourceIDsContext(ctx, unique); err != nil {
		return nil, err
	}

	var created *Collection
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var id int64
		err := tx.QueryRowContext(ctx,
			`INSERT INTO collections (name, description)
			 VALUES (?, ?)
			 RETURNING id`,
			name, description,
		).Scan(&id)
		if err != nil {
			if s.dialect.IsConflictError(err) {
				return collectionExistsError(name)
			}
			return fmt.Errorf("insert collection: %w", err)
		}

		for _, sid := range unique {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO collection_sources
				  (collection_id, source_id)
				 VALUES (?, ?)`,
				id, sid,
			); err != nil {
				return fmt.Errorf("link source %d: %w", sid, err)
			}
		}

		row := tx.QueryRowContext(ctx,
			`SELECT id, name, description, created_at
			 FROM collections WHERE id = ?`, id,
		)
		c, scanErr := scanCollection(row)
		if scanErr != nil {
			return scanErr
		}
		created = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// GetCollectionByName returns the collection with the given name and
// its member source IDs.
func (s *Store) GetCollectionByName(
	name string,
) (*CollectionWithSources, error) {
	return s.GetCollectionByNameContext(context.Background(), name)
}

// GetCollectionByNameContext is the request-aware form of
// GetCollectionByName.
func (s *Store) GetCollectionByNameContext(
	ctx context.Context,
	name string,
) (*CollectionWithSources, error) {
	c, err := s.collectionByNameContext(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.hydrateCollectionContext(ctx, c)
}

func (s *Store) collectionByNameContext(ctx context.Context, name string) (*Collection, error) {
	// A scoped caller sees only collections with an authorized member, so a
	// collection of other sources reads the same as a missing one.
	authorized, authorizedArgs := sourceScopeClause(ctx, "cs.source_id")
	if authorized != "" {
		authorized = ` AND EXISTS (SELECT 1 FROM collection_sources cs
		 WHERE cs.collection_id = collections.id` + authorized + `)`
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT id, name, description, created_at
		 FROM collections WHERE name = ?`+authorized, append([]any{name}, authorizedArgs...)...,
	)
	c, err := scanCollection(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCollectionNotFound
		}
		return nil, err
	}
	return c, nil
}

// ListCollections returns every collection with source IDs and
// message counts.
func (s *Store) ListCollections() ([]*CollectionWithSources, error) {
	return s.ListCollectionsContext(context.Background())
}

// ListCollectionsContext is the request-aware form of ListCollections.
func (s *Store) ListCollectionsContext(ctx context.Context) ([]*CollectionWithSources, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, description, created_at
		 FROM collections ORDER BY name`,
	)
	if err != nil {
		return nil, fmt.Errorf("list collections: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var collections []*Collection
	for rows.Next() {
		c, scanErr := scanCollection(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		collections = append(collections, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	result := make([]*CollectionWithSources, 0, len(collections))
	for _, c := range collections {
		hydrated, err := s.hydrateCollectionContext(ctx, c)
		if err != nil {
			return nil, err
		}
		result = append(result, hydrated)
	}
	return result, nil
}

func (s *Store) getCollectionIDContext(ctx context.Context, name string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM collections WHERE name = ?`, name,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrCollectionNotFound
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

// AddSourcesToCollection attaches sources to a collection. Idempotent.
// Rejects mutations of the auto-managed default collection.
func (s *Store) AddSourcesToCollection(name string, sourceIDs []int64) error {
	return s.AddSourcesToCollectionContext(context.Background(), name, sourceIDs)
}

// AddSourcesToCollectionContext is the request-aware form of
// AddSourcesToCollection.
func (s *Store) AddSourcesToCollectionContext(
	ctx context.Context,
	name string,
	sourceIDs []int64,
) error {
	if name == DefaultCollectionName {
		return ErrCollectionImmutable
	}
	if err := s.validateSourceIDsContext(ctx, sourceIDs); err != nil {
		return err
	}
	collID, err := s.getCollectionIDContext(ctx, name)
	if err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		for _, sid := range sourceIDs {
			if _, err := tx.ExecContext(ctx,
				s.dialect.InsertOrIgnore(
					`INSERT OR IGNORE INTO collection_sources
					  (collection_id, source_id)
					 VALUES (?, ?)`,
				),
				collID, sid,
			); err != nil {
				return fmt.Errorf("add source %d: %w", sid, err)
			}
		}
		return nil
	})
}

// RemoveSourcesFromCollection detaches sources. Idempotent.
// Rejects mutations of the auto-managed default collection.
func (s *Store) RemoveSourcesFromCollection(name string, sourceIDs []int64) error {
	return s.RemoveSourcesFromCollectionContext(context.Background(), name, sourceIDs)
}

// RemoveSourcesFromCollectionContext is the request-aware form of
// RemoveSourcesFromCollection.
func (s *Store) RemoveSourcesFromCollectionContext(
	ctx context.Context,
	name string,
	sourceIDs []int64,
) error {
	if name == DefaultCollectionName {
		return ErrCollectionImmutable
	}
	if err := s.validateSourceIDsContext(ctx, sourceIDs); err != nil {
		return err
	}
	collID, err := s.getCollectionIDContext(ctx, name)
	if err != nil {
		return err
	}
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		for _, sid := range sourceIDs {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM collection_sources
				 WHERE collection_id = ? AND source_id = ?`,
				collID, sid,
			); err != nil {
				return fmt.Errorf("remove source %d: %w", sid, err)
			}
		}
		return nil
	})
}

func collectionExistsError(name string) error {
	return fmt.Errorf("collection %q already exists: %w", name, ErrCollectionExists)
}

func (s *Store) RenameCollectionContext(ctx context.Context, name, newName string) (string, error) {
	name = strings.TrimSpace(name)
	newName = strings.TrimSpace(newName)
	if name == "" || newName == "" {
		return "", ErrCollectionNameRequired
	}
	if name == DefaultCollectionName {
		return "", ErrCollectionImmutable
	}
	if name == newName {
		if _, err := s.getCollectionIDContext(ctx, name); err != nil {
			return "", err
		}
		return "", collectionExistsError(newName)
	}
	var stored string
	err := s.db.QueryRowContext(ctx,
		`UPDATE collections SET name = ? WHERE name = ? RETURNING name`, newName, name,
	).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", ErrCollectionNotFound
	case err == nil:
		return stored, nil
	case s.dialect.IsConflictError(err):
		return "", collectionExistsError(newName)
	default:
		return "", fmt.Errorf("rename collection: %w", err)
	}
}

// DeleteCollection drops the collection. Sources and messages untouched.
// Rejects deletion of the auto-managed default collection.
func (s *Store) DeleteCollection(name string) error {
	return s.DeleteCollectionContext(context.Background(), name)
}

// DeleteCollectionContext is the request-aware form of DeleteCollection.
func (s *Store) DeleteCollectionContext(ctx context.Context, name string) error {
	if name == DefaultCollectionName {
		return ErrCollectionImmutable
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM collections WHERE name = ?`, name,
	)
	if err != nil {
		return fmt.Errorf("delete collection: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrCollectionNotFound
	}
	return nil
}

func (s *Store) hydrateCollectionContext(
	ctx context.Context,
	c *Collection,
) (*CollectionWithSources, error) {
	sourceIDs, err := s.collectionSourceIDsContext(ctx, c)
	if err != nil {
		return nil, err
	}

	var count, sourceDeleted int64
	if len(sourceIDs) > 0 {
		count, err = s.CountActiveMessagesContext(ctx, sourceIDs...)
		if err != nil {
			return nil, err
		}
		sourceDeleted, err = s.CountSourceDeletedMessagesContext(ctx, sourceIDs...)
		if err != nil {
			return nil, err
		}
	}

	return &CollectionWithSources{
		Collection:         *c,
		SourceIDs:          sourceIDs,
		MessageCount:       count,
		SourceDeletedCount: sourceDeleted,
	}, nil
}

func scanCollection(row interface {
	Scan(dest ...any) error
}) (*Collection, error) {
	var c Collection
	if err := row.Scan(
		&c.ID, &c.Name, &c.Description, &c.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) validateSourceIDsContext(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	query := "SELECT id FROM sources WHERE id IN (" +
		strings.Join(placeholders, ",") + ")"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("validate source IDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	found := make(map[int64]bool, len(ids))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if !found[id] {
			return fmt.Errorf("source %d not found", id)
		}
	}
	return nil
}

func uniqueInt64s(in []int64) []int64 {
	seen := make(map[int64]bool, len(in))
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// GetCollectionSourceIDs returns the current members of a named collection.
func (s *Store) GetCollectionSourceIDs(name string) ([]int64, error) {
	return s.GetCollectionSourceIDsContext(context.Background(), name)
}

func (s *Store) GetCollectionSourceIDsContext(ctx context.Context, name string) ([]int64, error) {
	c, err := s.collectionByNameContext(ctx, name)
	if err != nil {
		return nil, err
	}
	ids, err := s.collectionSourceIDsContext(ctx, c)
	if err != nil {
		return nil, err
	}
	return append([]int64{}, ids...), nil
}

func (s *Store) collectionSourceIDsContext(ctx context.Context, c *Collection) ([]int64, error) {
	authorized, authorizedArgs := sourceScopeClause(ctx, "source_id")
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_id FROM collection_sources
		 WHERE collection_id = ?`+authorized+`
		 ORDER BY source_id`,
		append([]any{c.ID}, authorizedArgs...)...,
	)
	if err != nil {
		return nil, fmt.Errorf("load sources for %s: %w", c.Name, err)
	}
	var sourceIDs []int64
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		sourceIDs = append(sourceIDs, sid)
	}
	// Idiomatic ordering: check rows.Err() before closing so the
	// iteration error is observed against an open rows handle.
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	return sourceIDs, nil
}
