// Package duckdbutil owns resource-bounded DuckDB connection setup.
package duckdbutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var duckDBSizePattern = regexp.MustCompile(`(?i)^[1-9][0-9]*(B|KB|MB|GB|TB|KIB|MIB|GIB|TIB)$`)

// Policy defines the complete resource policy for one DuckDB connection.
type Policy struct {
	MemoryLimit          string
	Threads              int
	TempDirectory        string
	MaxTempDirectorySize string
}

// InteractiveOverrides contains optional interactive/daemon-query policy
// values. Empty size values and zero threads retain InteractivePolicy
// defaults. The memory default scales with available memory; the temp limit is
// sized for a laptop-scale archive: a query that spills
// past max_temp_directory_size fails outright with a DuckDB out-of-memory
// error rather than running slowly, so a large archive needs to raise them.
type InteractiveOverrides struct {
	MemoryLimit          string
	Threads              int
	MaxTempDirectorySize string
}

// BuilderOverrides contains optional cache-builder policy values. Empty size
// values and zero threads retain BuilderPolicy defaults.
type BuilderOverrides struct {
	MemoryLimit          string
	Threads              int
	MaxTempDirectorySize string
}

// InteractivePolicy returns the bounded policy for daemon-side queries.
func InteractivePolicy(tempDirectory string) Policy {
	return InteractivePolicyWithOverrides(tempDirectory, InteractiveOverrides{})
}

// InteractivePolicyWithOverrides applies non-zero overrides to
// InteractivePolicy.
func InteractivePolicyWithOverrides(tempDirectory string, overrides InteractiveOverrides) Policy {
	memoryLimit := overrides.MemoryLimit
	if memoryLimit == "" {
		memoryLimit = defaultMemoryLimit(queryMemoryBudget)
	}
	policy := Policy{
		MemoryLimit:          memoryLimit,
		Threads:              min(runtime.GOMAXPROCS(0), 4),
		TempDirectory:        tempDirectory,
		MaxTempDirectorySize: "2GB",
	}
	if overrides.Threads != 0 {
		policy.Threads = overrides.Threads
	}
	if overrides.MaxTempDirectorySize != "" {
		policy.MaxTempDirectorySize = overrides.MaxTempDirectorySize
	}
	return policy
}

// BuilderPolicy returns the bounded policy for cache derivation processes.
func BuilderPolicy(tempDirectory string) Policy {
	return BuilderPolicyWithOverrides(tempDirectory, BuilderOverrides{})
}

// BuilderPolicyWithOverrides applies non-zero overrides to BuilderPolicy.
func BuilderPolicyWithOverrides(tempDirectory string, overrides BuilderOverrides) Policy {
	memoryLimit := overrides.MemoryLimit
	if memoryLimit == "" {
		memoryLimit = defaultMemoryLimit(builderMemoryBudget)
	}
	policy := Policy{
		MemoryLimit:          memoryLimit,
		Threads:              min(runtime.GOMAXPROCS(0), 2),
		TempDirectory:        tempDirectory,
		MaxTempDirectorySize: "32GB",
	}
	if overrides.Threads != 0 {
		policy.Threads = overrides.Threads
	}
	if overrides.MaxTempDirectorySize != "" {
		policy.MaxTempDirectorySize = overrides.MaxTempDirectorySize
	}
	return policy
}

// BuilderError adds actionable resource guidance to a cache builder exhaustion
// error while preserving its cause. Pass the policy used to open the connection.
func BuilderError(err error, policy Policy) error {
	if _, annotated := errors.AsType[*builderResourceError](err); annotated {
		return err
	}
	if !IsOutOfMemory(err) {
		return err
	}
	return &builderResourceError{fmt.Errorf("%w; cache builder limits: analytics.builder_memory_limit=%s, "+
		"analytics.builder_threads=%d, analytics.builder_temp_limit=%s; "+
		"check available memory and free disk space before raising the relevant "+
		"builder limit in config.toml, or reduce analytics.builder_threads; "+
		"retry with msgvault build-cache", err,
		policy.MemoryLimit, policy.Threads, policy.MaxTempDirectorySize)}
}

// A nested build must retain the policy of the connection that actually failed.
type builderResourceError struct{ error }

func (e *builderResourceError) Unwrap() error { return e.error }

var skipExtensionSignatures bool

// SkipExtensionSignaturesForTest makes Open load extensions without checking
// their signatures. DuckDB hashes the whole extension on every load, which
// takes longer than opening a small test archive. Call it from TestMain.
func SkipExtensionSignaturesForTest() { skipExtensionSignatures = true }

// CheckExtensionSignaturesForTest turns the check back on until cleanup runs.
func CheckExtensionSignaturesForTest(cleanup func(func())) {
	previous := skipExtensionSignatures
	skipExtensionSignatures = false
	cleanup(func() { skipExtensionSignatures = previous })
}

// Open creates one in-memory DuckDB connection and applies policy before any
// analytical work can run.
func Open(ctx context.Context, policy Policy) (*sql.DB, error) {
	if !Available {
		return nil, errors.New("DuckDB requires a build with CGO enabled")
	}
	if err := policy.validate(); err != nil {
		return nil, err
	}
	// Bound both pools before DuckDB starts them; applying limits after opening
	// still pays for the host-sized default pools during initialization.
	dsn := fmt.Sprintf("?threads=%d&async_threads=%d", policy.Threads, policy.Threads)
	if skipExtensionSignatures {
		dsn += "&allow_unsigned_extensions=true"
	}
	db, err := sql.Open("duckdb", dsn)
	if err != nil {
		return nil, fmt.Errorf("open duckdb: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := Apply(ctx, db, policy); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Apply validates and installs a complete resource policy on db.
func Apply(ctx context.Context, db *sql.DB, policy Policy) error {
	if db == nil {
		return errors.New("apply duckdb policy: nil database")
	}
	if err := policy.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(policy.TempDirectory, 0o700); err != nil {
		return fmt.Errorf("create duckdb temp directory: %w", err)
	}

	quotedTemp := strings.ReplaceAll(filepath.Clean(policy.TempDirectory), "'", "''")
	settings := []struct {
		name string
		sql  string
	}{
		{name: "memory_limit", sql: "SET memory_limit = '" + policy.MemoryLimit + "'"},
		{name: "threads", sql: fmt.Sprintf("SET threads = %d", policy.Threads)},
		{name: "async_threads", sql: fmt.Sprintf("SET async_threads = %d", policy.Threads)},
		// Without these, the allocator keeps freed query memory while idle.
		{name: "allocator_background_threads", sql: "SET allocator_background_threads = true"},
		{name: "preserve_insertion_order", sql: "SET preserve_insertion_order = false"},
		{name: "temp_directory", sql: "SET temp_directory = '" + quotedTemp + "'"},
		{name: "max_temp_directory_size", sql: "SET max_temp_directory_size = '" + policy.MaxTempDirectorySize + "'"},
	}
	for _, setting := range settings {
		if _, err := db.ExecContext(ctx, setting.sql); err != nil {
			return fmt.Errorf("set duckdb %s: %w", setting.name, err)
		}
	}
	return nil
}

func (policy Policy) validate() error {
	if policy.Threads <= 0 {
		return errors.New("apply duckdb policy: threads must be positive")
	}
	if !ValidSize(policy.MemoryLimit) {
		return fmt.Errorf("apply duckdb policy: invalid memory limit %q", policy.MemoryLimit)
	}
	if !ValidSize(policy.MaxTempDirectorySize) {
		return fmt.Errorf("apply duckdb policy: invalid temp-directory limit %q", policy.MaxTempDirectorySize)
	}
	if policy.TempDirectory == "" || !filepath.IsAbs(policy.TempDirectory) {
		return errors.New("apply duckdb policy: temp directory must be absolute")
	}
	return nil
}

// ValidSize reports whether value is a positive integer followed by a
// case-insensitive DuckDB byte-size unit.
func ValidSize(value string) bool {
	return duckDBSizePattern.MatchString(value)
}
