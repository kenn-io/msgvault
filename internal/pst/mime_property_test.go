//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package pst

import (
	"bytes"
	"encoding/hex"
	"net/mail"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestBuildRFC5322_ThreadingHeaderPrecedenceProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		mapiID := "mapi-" + hex.EncodeToString(hegel.Draw(ht, hegel.Binary(0, 49))) + "@example.test"
		originalID := "original-" + hex.EncodeToString(hegel.Draw(ht, hegel.Binary(0, 49))) + "@example.test"
		headers := "From: sender@example.test\r\n"
		want := "<" + mapiID + ">"
		if hegel.Draw(ht, hegel.Booleans()) {
			headers += "mEsSaGe-ID:\r\n\t<" + originalID + ">\r\n"
			want = "<" + originalID + ">"
		}
		raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: headers, MessageID: mapiID, BodyText: "Body"}, nil)
		require.NoError(ht, err)
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		require.NoError(ht, err)
		assert.Equal(ht, want, strings.TrimSpace(parsed.Header.Get("Message-ID")))
		assert.Len(ht, parsed.Header["Message-Id"], 1)
	})
}
