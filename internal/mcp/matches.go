package mcp

import "go.kenn.io/msgvault/internal/vector/chunkmatch"

// messageMatch is the unified excerpt shape for search_in_message and
// search_message_bodies (keyword, vector, and hybrid). Keyword matches always
// carry a raw-body char_offset and line. Vector locations are omitted when
// preprocessing prevents an exact raw-body mapping. score is set for vector
// chunk matches only.
type messageMatch struct {
	CharOffset *int     `json:"char_offset,omitzero"`
	Snippet    string   `json:"snippet"`
	Line       *int     `json:"line,omitzero"`
	Score      *float64 `json:"score,omitzero"`
}

func messageMatchesFromChunks(matches []chunkmatch.Match) []messageMatch {
	if len(matches) == 0 {
		return nil
	}
	out := make([]messageMatch, len(matches))
	for i, match := range matches {
		score := match.Score
		out[i] = messageMatch{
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
func bodyContextSnippetsToMatches(snippets []string, truncated bool) ([]messageMatch, bool) {
	matches := make([]messageMatch, 0, len(snippets))
	for _, snippet := range snippets {
		if len(matches) >= maxContextSnippets {
			truncated = true
			break
		}
		matches = append(matches, messageMatch{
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
