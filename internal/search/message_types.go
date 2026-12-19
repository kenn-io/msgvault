package search

import (
	"fmt"
	"sort"
	"strings"
)

// UnknownMessageTypesError is returned when a query filters on a
// message_type the archive never held. The archive is the only truth about
// which types exist: an advertised list in help text or a schema can be
// stale, but a type the store has zero rows for can never match, and
// returning an empty page for it reads as "nothing found" instead of "no
// such type here". The error names the offending values and the types the
// archive does have, so a reader learns the vocabulary in the same breath.
type UnknownMessageTypesError struct {
	Unknown []string
	Present []string
}

func (e *UnknownMessageTypesError) Error() string {
	quoted := make([]string, len(e.Unknown))
	for i, t := range e.Unknown {
		quoted[i] = fmt.Sprintf("%q", t)
	}
	verb := "matches"
	noun := "message_type"
	if len(e.Unknown) > 1 {
		verb = "match"
		noun = "message_type values"
	}
	return fmt.Sprintf(
		"%s %s %s no messages in this archive (types present: %s)",
		noun, strings.Join(quoted, ", "), verb, strings.Join(sortedCopy(e.Present), ", "),
	)
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// ValidateMessageTypes checks the query's message_type filters against the
// types the queried archive actually holds. present is the distinct set of
// message_type values in the archive (empty-string rows excluded); an empty
// present set means the archive holds nothing at all, in which case every
// message_type filter fails loudly rather than returning an empty page.
// Duplicates in either slice are fine; the check is set membership.
func (q *Query) ValidateMessageTypes(present []string) error {
	if len(q.MessageTypes) == 0 {
		return nil
	}
	held := make(map[string]struct{}, len(present))
	for _, t := range present {
		held[t] = struct{}{}
	}
	var unknown []string
	seen := make(map[string]struct{}, len(q.MessageTypes))
	for _, t := range q.MessageTypes {
		if _, ok := held[t]; !ok {
			if _, dup := seen[t]; !dup {
				seen[t] = struct{}{}
				unknown = append(unknown, t)
			}
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return &UnknownMessageTypesError{Unknown: unknown, Present: present}
}
