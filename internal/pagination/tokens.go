// Package pagination provides helpers for traversing paginated responses.
package pagination

// Tokens tracks page tokens and reports whether a token has already appeared.
type Tokens map[string]bool

// Repeated records token and reports whether it was recorded before.
func (t Tokens) Repeated(token string) bool {
	seen := t[token]
	t[token] = true
	return seen
}
