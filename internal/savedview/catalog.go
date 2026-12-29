package savedview

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/msgvault/internal/jsonexact"
	"go.kenn.io/msgvault/internal/store"
)

type sourceLister interface {
	ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
}

// Catalog persists saved views and supplies the sources used to check their filters.
type Catalog struct {
	sourceLister

	db      store.LoggedWriter
	dialect store.Dialect
}

func NewCatalog(st *store.Store) *Catalog {
	db, dialect := st.LoggedWriter()
	return &Catalog{sourceLister: st, db: db, dialect: dialect}
}

func (s *Catalog) CreateSavedView(ctx context.Context, input store.SavedViewInput) (*store.SavedView, error) {
	validated, err := validateSavedViewInput(input)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`
		INSERT INTO saved_views (name, description, canonical_state, schema_version)
		VALUES (?, ?, %s, ?)
		RETURNING id, name, description, canonical_state, schema_version,
		          revision, created_at, updated_at
	`, s.dialect.JSONBindExpr())
	view, err := scanSavedView(s.db.QueryRowContext(ctx, query,
		validated.Name, validated.Description, string(validated.CanonicalState), validated.SchemaVersion))
	if err != nil {
		if s.dialect.IsConflictError(err) {
			return nil, store.ErrSavedViewNameConflict
		}
		return nil, fmt.Errorf("create saved view: %w", err)
	}
	return view, nil
}

func (s *Catalog) ListSavedViews(ctx context.Context) ([]store.SavedView, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, description, canonical_state, schema_version,
		       revision, created_at, updated_at
		FROM saved_views
		ORDER BY LOWER(name), id
	`)
	if err != nil {
		return nil, fmt.Errorf("list saved views: %w", err)
	}
	defer func() { _ = rows.Close() }()

	views := make([]store.SavedView, 0)
	for rows.Next() {
		view, scanErr := scanSavedView(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan saved view: %w", scanErr)
		}
		views = append(views, *view)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate saved views: %w", err)
	}
	return views, nil
}

func (s *Catalog) GetSavedView(ctx context.Context, id int64) (*store.SavedView, error) {
	view, err := scanSavedView(s.db.QueryRowContext(ctx, `
		SELECT id, name, description, canonical_state, schema_version,
		       revision, created_at, updated_at
		FROM saved_views
		WHERE id = ?
	`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrSavedViewNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get saved view %d: %w", id, err)
	}
	return view, nil
}

func (s *Catalog) UpdateSavedView(
	ctx context.Context, id, expectedRevision int64, input store.SavedViewInput,
) (*store.SavedView, error) {
	validated, err := validateSavedViewInput(input)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`
		UPDATE saved_views
		SET name = ?, description = ?, canonical_state = %s, schema_version = ?,
		    revision = revision + 1, updated_at = %s
		WHERE id = ? AND revision = ?
		RETURNING id, name, description, canonical_state, schema_version,
		          revision, created_at, updated_at
	`, s.dialect.JSONBindExpr(), s.dialect.Now())
	view, err := scanSavedView(s.db.QueryRowContext(ctx, query,
		validated.Name, validated.Description, string(validated.CanonicalState), validated.SchemaVersion,
		id, expectedRevision))
	if err == nil {
		return view, nil
	}
	if s.dialect.IsConflictError(err) {
		return nil, store.ErrSavedViewNameConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("update saved view %d: %w", id, err)
	}
	return nil, s.savedViewCASMiss(ctx, id)
}

func (s *Catalog) DeleteSavedView(ctx context.Context, id, expectedRevision int64) error {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM saved_views WHERE id = ? AND revision = ?`, id, expectedRevision)
	if err != nil {
		return fmt.Errorf("delete saved view %d: %w", id, err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read saved view delete result: %w", err)
	}
	if deleted == 1 {
		return nil
	}
	return s.savedViewCASMiss(ctx, id)
}

func (s *Catalog) savedViewCASMiss(ctx context.Context, id int64) error {
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT revision FROM saved_views WHERE id = ?`, id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrSavedViewNotFound
	}
	if err != nil {
		return fmt.Errorf("check saved view %d after revision miss: %w", id, err)
	}
	return store.ErrSavedViewRevisionConflict
}

func validateSavedViewInput(input store.SavedViewInput) (store.SavedViewInput, error) {
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		return store.SavedViewInput{}, fmt.Errorf("%w: name is required", store.ErrSavedViewInvalidState)
	}
	if input.SchemaVersion < 1 || input.SchemaVersion > store.CurrentSavedViewSchemaVersion {
		return store.SavedViewInput{}, fmt.Errorf("%w: got %d, support 1 through %d",
			store.ErrSavedViewUnsupportedSchemaVersion, input.SchemaVersion, store.CurrentSavedViewSchemaVersion)
	}
	trimmedState := bytes.TrimSpace(input.CanonicalState)
	if err := store.ValidateSavedViewStateJSON(trimmedState); err != nil {
		return store.SavedViewInput{}, err
	}

	decoder := jsontext.NewDecoder(bytes.NewReader(trimmedState), json.RejectUnknownMembers(true), jsonexact.PreserveNumbers)

	var envelope store.SavedViewStateEnvelope
	if err := json.UnmarshalDecode(decoder, &envelope); err != nil {
		return store.SavedViewInput{}, fmt.Errorf("%w: %w", store.ErrSavedViewInvalidState, err)
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		return store.SavedViewInput{}, fmt.Errorf("%w: canonical state must contain one JSON object", store.ErrSavedViewInvalidState)
	}
	if err := store.ValidateSavedViewState(envelope); err != nil {
		return store.SavedViewInput{}, err
	}
	canonical, err := json.Marshal(envelope, json.Deterministic(true))
	if err != nil {
		return store.SavedViewInput{}, fmt.Errorf("%w: %w", store.ErrSavedViewInvalidState, err)
	}
	input.CanonicalState = canonical
	return input, nil
}

func scanSavedView(row interface{ Scan(dest ...any) error }) (*store.SavedView, error) {
	var (
		view        store.SavedView
		description sql.NullString
		state       []byte
	)
	if err := row.Scan(
		&view.ID, &view.Name, &description, &state, &view.SchemaVersion,
		&view.Revision, &view.CreatedAt, &view.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if description.Valid {
		view.Description = &description.String
	}
	view.CanonicalState = jsontext.Value(append([]byte(nil), state...))
	return &view, nil
}
