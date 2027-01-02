package draftlint

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name, body, kind, code, severity string
	}{
		{name: "signature", body: "Best, [Your Name]", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "formal greeting", body: "您好[Your Name]", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "greeting", body: "你好[NAME]，", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "emphasis", body: "_[NAME]_", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "name", body: "Hi [name]", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "company", body: "At [CoMpAnY]", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "placeholder", body: "Hi FIRST_NAME,\n\nThanks", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "double brace", body: "Hi {{name}}", code: CodeUnresolvedPlaceholder, severity: "error"},
		{name: "angle", body: "see <URL>", code: CodeUnresolvedPlaceholder, severity: "warn"},
		{name: "single letter angle", body: "Use <A> or List<T>"},
		{name: "brace", body: "use {id}", code: CodeUnresolvedPlaceholder, severity: "warn"},
		{name: "todo", body: "TODO: review", code: CodeUnresolvedPlaceholder, severity: "warn"},
		{name: "xxx", body: "XXX", code: CodeUnresolvedPlaceholder, severity: "warn"},
		{name: "literal braces", body: "use {1,2}"},
		{name: "empty", body: " \n", code: CodeEmptyBody, severity: "error"},
		{name: "forward empty", kind: "forward"},
		{name: "index", body: "row[name]"},
		{name: "markdown link", body: "[company](url)"},
		{name: "clean", body: "Thanks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Check(Input{Kind: tc.kind, Channel: "chat", Body: tc.body})
			if tc.code == "" {
				assert.Nil(t, r.Warnings)
				return
			}
			require.Len(t, r.Warnings, 1)
			assert.Equal(t, tc.code, r.Warnings[0].Code)
			assert.Equal(t, tc.severity, r.Warnings[0].Severity)
			assert.Equal(t, tc.severity == "error", r.Blocking())
		})
	}
}

func TestCheckSpansCountRunes(t *testing.T) {
	r := Check(Input{Body: "😂 привет FIRST_NAME and {{name}}"})
	require.Len(t, r.Warnings, 2)
	assert.Equal(t, &Span{9, 19}, r.Warnings[0].Span)
	assert.Equal(t, &Span{24, 32}, r.Warnings[1].Span)
}

func TestCheckIgnoresQuotedPlaceholders(t *testing.T) {
	body := "Thanks\nOn Monday someone wrote:\n> Hello FIRST_NAME\n"
	r := Check(Input{Channel: "email", Body: body})
	assert.Empty(t, r.Warnings)
	r = Check(Input{Channel: "chat", Body: body})
	require.Len(t, r.Warnings, 1)
	assert.Equal(t, CodeUnresolvedPlaceholder, r.Warnings[0].Code)
}

func TestCheckEmailEmptyAuthoredText(t *testing.T) {
	quoted := "> Can we move the visit?\n"
	r := Check(Input{Kind: "reply", Channel: "email", Body: quoted})
	require.Len(t, r.Warnings, 1)
	assert.Equal(t, CodeEmptyBody, r.Warnings[0].Code)
	assert.True(t, r.Blocking())

	assert.Empty(t, Check(Input{Kind: "reply", Channel: "email", Body: "Yes\n" + quoted}).Warnings)
	assert.Empty(t, Check(Input{Kind: "forward", Channel: "email", Body: quoted}).Warnings)
}

func TestCheckEmailEmptyBodyIgnoresQuotesOutsideReplies(t *testing.T) {
	for _, kind := range []string{"compose", "edit"} {
		r := Check(Input{Kind: kind, Channel: "email", Body: ">50% approved\n"})
		assert.Empty(t, r.Warnings, kind)
	}
}
