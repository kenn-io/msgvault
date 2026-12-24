package query

import "context"

// CollectionScope is the read-only projection used by clients that can
// present named source collections. SourceIDs is non-nil and empty for an
// explicitly empty collection, which means match nothing.
type CollectionScope struct {
	Name      string
	SourceIDs []int64
}

// CollectionScopeLister is an optional query capability. It projects the
// existing store collection catalog without widening the query.Engine
// contract. The catalog excludes the built-in All collection.
type CollectionScopeLister interface {
	ListCollectionScopes(ctx context.Context) ([]CollectionScope, error)
}

// CollectionScopeGetter looks up one named collection.
type CollectionScopeGetter interface {
	GetCollectionScope(ctx context.Context, name string) (CollectionScope, error)
}

type SourceLookup interface {
	SourceExists(context.Context, int64) (bool, error)
}
