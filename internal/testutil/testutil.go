// Package testutil provides test helpers for msgvault tests.
//
// The package is organized into focused files:
//   - assert.go: small generic helpers (MakeSet)
//   - store_helpers.go: database test setup (NewTestStore)
//   - fs_helpers.go: filesystem operations (WriteFile)
//   - builders.go: test data builders
//   - encoding.go: encoding test helpers
//   - cancel_after_commit.go: cancel a context right after a SQL commit
package testutil
