package messages

import (
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/vector/chunkmatch"
)

func messageMatchesFromChunks(matches []chunkmatch.Match) []searchapi.MessageMatch {
	if len(matches) == 0 {
		return nil
	}
	out := make([]searchapi.MessageMatch, len(matches))
	for i, match := range matches {
		score := match.Score
		out[i] = searchapi.MessageMatch{
			CharOffset: match.CharOffset,
			Snippet:    match.Snippet,
			Line:       match.Line,
			Score:      &score,
		}
	}
	return out
}

// bodyContextSnippetsToMatches converts backend-provided body context snippets
// into messageMatch values. Body-search backends do not expose source offsets,
// so locations remain absent rather than triggering per-result body hydration.
func bodyContextSnippetsToMatches(snippets []string, truncated bool) ([]searchapi.MessageMatch, bool) {
	matches := make([]searchapi.MessageMatch, 0, len(snippets))
	for _, snippet := range snippets {
		if len(matches) >= maxContextSnippets {
			truncated = true
			break
		}
		matches = append(matches, searchapi.MessageMatch{
			Snippet: snippet,
		})
	}
	return matches, truncated
}

func floatArg(args map[string]any, key string, def float64) float64 {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	return v
}
