package dbcore

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCleanPostgresArgs(t *testing.T) {
	const query = "UPDATE t SET a = $1, b = $2::JSONB, c = $3 WHERE d = $4 AND e = $5 AND f = $6"
	pointer := "p\x00"
	args := []any{
		"a\x00b\xff", `{"k":"x\u0000y","path":"c:\\u0000","both":"\\\u0000"}`,
		sql.NullString{String: "n\x00", Valid: true}, []string{"ok", "bad\xfe"}, &pointer, []byte("raw\x00\xff"),
	}
	original := append([]any(nil), args...)

	assert.Equal(t, []any{
		"a\ufffdb\ufffd", `{"k":"x\ufffdy","path":"c:\\u0000","both":"\\\ufffd"}`,
		"n\ufffd", []string{"ok", "bad\ufffd"}, "p\ufffd", []byte("raw\x00\xff"),
	}, cleanPostgresArgs(query, args))
	assert.Equal(t, original, args, "the caller's values must not change")

	text := `literal \u0000 outside JSON`
	assert.Equal(t, []any{text}, cleanPostgresArgs("SELECT $1", []any{text}))
}
