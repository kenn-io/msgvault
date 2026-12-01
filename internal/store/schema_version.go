package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// SchemaVersion identifies a completed InitSchemaContext. Increment it for any
// main archive schema change, including indexes, or required data migration.
// Runtime-only consumers require an exact match and never run migrations.
// TestSchemaVersionContract catches most missed bumps. API, cache and optional
// vector backend versions are independent.
const SchemaVersion = 57

// SchemaVersionContext reads the stored completion marker without migrating.
// A missing marker identifies a legacy archive and returns zero.
func (s *Store) SchemaVersionContext(ctx context.Context) (int, error) {
	var exists bool
	query := "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'archive_metadata')"
	if s.IsPostgreSQL() {
		query = "SELECT to_regclass('archive_metadata') IS NOT NULL"
	}
	if err := s.db.QueryRowContext(ctx, query).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM archive_metadata WHERE key = 'schema_version'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(value)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("invalid archive schema version %q", value)
	}
	return version, nil
}

// ValidateSchemaContext performs read-only readiness checks. Only setup runs
// InitSchemaContext; callers with a runtime role must never try to repair here.
func (s *Store) ValidateSchemaContext(ctx context.Context) error {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return err
	}
	if version != SchemaVersion {
		return fmt.Errorf("archive schema version %d does not match %d; run setup with the matching release", version, SchemaVersion)
	}
	return s.validateArchiveUIDContext(ctx)
}

// InitSchemaUnlessCurrentContext prepares an archive for writes. Current
// PostgreSQL archives validate identity, repair account identity keys, and
// reconcile system seeds and the default collection without schema DDL.
// Concurrent index retries wait for the full initializer on upgrade,
// msgvault migrate, or setup. Other archives run the full initializer.
func (s *Store) InitSchemaUnlessCurrentContext(ctx context.Context) error {
	if s.IsPostgreSQL() {
		version, err := s.SchemaVersionContext(ctx)
		if err != nil {
			return err
		}
		if version == SchemaVersion {
			if err := s.validateArchiveUIDContext(ctx); err != nil {
				return err
			}
			if err := s.ensureAccountIdentityAddressKeys(ctx); err != nil {
				return err
			}
			if err := s.EnsureSeededAttributeDefinitionsContext(ctx); err != nil {
				return fmt.Errorf("ensure seeded attribute definitions: %w", err)
			}
			if err := s.EnsureSeededRelationshipTypesContext(ctx); err != nil {
				return err
			}
			return s.EnsureDefaultCollectionContext(ctx)
		}
	}
	return s.InitSchemaContext(ctx)
}

// PrepareSchemaForDaemonContext installs the schema needed for runtime reads
// and writes, returning the remaining upgrade work for an existing archive.
// The returned function can be retried after an incomplete pass.
func (s *Store) PrepareSchemaForDaemonContext(ctx context.Context) (func(context.Context) error, error) {
	if s.IsPostgreSQL() {
		return nil, s.InitSchemaUnlessCurrentContext(ctx)
	}
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return nil, err
	}
	if version > SchemaVersion {
		return nil, fmt.Errorf("archive schema version %d is newer than supported version %d", version, SchemaVersion)
	}
	if version == SchemaVersion {
		return nil, s.InitSchemaUnlessCurrentContext(ctx)
	}
	if version == 0 {
		var exists bool
		query := `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'messages')`
		if err := s.db.QueryRowContext(ctx, query).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, s.InitSchemaContext(ctx)
		}
	}
	var deferred []func(context.Context) error
	if err := s.initSchemaPhasesContext(ctx, &deferred); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		for _, work := range deferred {
			if err := work(ctx); err != nil {
				return err
			}
		}
		s.optimizeSQLiteBestEffort(ctx, "schema initialization", false)
		return nil
	}, nil
}

func (s *Store) validateArchiveUIDContext(ctx context.Context) error {
	uid, err := s.ArchiveUIDContext(ctx)
	if err != nil {
		return err
	}
	if uid == "" {
		return ErrArchiveIdentityCorrupt
	}
	return nil
}
