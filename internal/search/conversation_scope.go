package search

import (
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/explorecatalog"
)

type ConversationScope []explorecatalog.ScopeValue

// IDList renders only parsed integers to avoid SQLite's bind limit.
func IDList(ids []int64) string {
	var buf []byte
	for i, id := range ids {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = strconv.AppendInt(buf, id, 10)
	}
	return string(buf)
}

func (scope ConversationScope) IDList(sources bool) string {
	var ids []int64
	for _, item := range scope {
		if item.IsSource == sources {
			ids = append(ids, item.ID)
		}
	}
	return IDList(ids)
}

func (scope ConversationScope) Condition(prefix string) string {
	var parts []string
	if ids := scope.IDList(true); ids != "" {
		parts = append(parts, prefix+"source_id IN ("+ids+")")
	}
	if ids := scope.IDList(false); ids != "" {
		parts = append(parts, prefix+"conversation_id IN ("+ids+")")
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}
