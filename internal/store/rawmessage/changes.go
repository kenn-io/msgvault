package rawmessage

import (
	"bytes"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"regexp"
	"slices"
	"strings"
)

const discordRawFormat = "discord_json"

// Discord signs its attachment links again on every fetch, rotating ex, is, and
// hm query parameters without an edit. These links also appear in embeds,
// forwarded and quoted messages, and components. Unescaped quotes keep message
// text out, while non-signature query parameters and fragments are preserved so
// real URL edits still archive the earlier raw payload.
var discordSignedLinkRE = regexp.MustCompile(
	`("(?:proxy_)?(?:icon_)?url"\s*:\s*"https://(?:cdn\.discordapp\.com|media\.discordapp\.net)/(?:ephemeral-)?attachments/[^"?#\\]+)\?([^"#\\]*(?:\\.[^"#\\]*)*)((?:#(?:[^"\\]|\\.)*)?")`)

// Presigned S3 and Google Cloud Storage links change these query parameters.
// A trailing hyphen matches every parameter with that prefix.
var mediaSignatureKeys = []string{"signature", "Signature", "Expires", "X-Amz-", "X-Goog-"}

// Other providers re-sign these media links without an edit.
var signedMediaLinkREs = map[string]*regexp.Regexp{
	"inline_cli_json": mediaLinkRE(`cdn_url`),
	"inline_mcp_json": mediaLinkRE(`url`),
	"chatwoot_json":   mediaLinkRE(`(?:data|recording)_url`),
	"circleback_json": mediaLinkRE(`recordingUrl`),
	// Calls taken from Chatwoot keep its payload.
	"meeting_json": mediaLinkRE(`(?:data|recording)_url`),
}

func mediaLinkRE(field string) *regexp.Regexp {
	return regexp.MustCompile(`("` + field + `"\s*:\s*"https://[^"?#\\]+)\?([^"#\\]*(?:\\.[^"#\\]*)*)((?:#(?:[^"\\]|\\.)*)?")`)
}

func mediaPayloadChanged(old, plain []byte, format string) bool {
	re := signedMediaLinkREs[format]
	return re == nil || !bytes.Equal(stripSignatureParams(re, old, mediaSignatureKeys...), stripSignatureParams(re, plain, mediaSignatureKeys...))
}

func stripSignatureParams(re *regexp.Regexp, raw []byte, signatureKeys ...string) []byte {
	return re.ReplaceAllFunc(raw, func(match []byte) []byte {
		parts := re.FindSubmatch(match)
		// Some encoders write & as \u0026.
		query := bytes.Split(bytes.ReplaceAll(parts[2], []byte(`\u0026`), []byte("&")), []byte("&"))
		kept := make([][]byte, 0, len(query))
		droppedSig := false
		for _, param := range query {
			key, _, _ := bytes.Cut(param, []byte("="))
			if slices.ContainsFunc(signatureKeys, func(signature string) bool {
				return string(key) == signature || strings.HasSuffix(signature, "-") && strings.HasPrefix(string(key), signature)
			}) {
				droppedSig = true
				continue
			}
			kept = append(kept, param)
		}
		if droppedSig {
			for len(kept) > 0 && len(kept[len(kept)-1]) == 0 {
				kept = kept[:len(kept)-1]
			}
		}
		var out bytes.Buffer
		out.Grow(len(match))
		out.Write(parts[1])
		if len(kept) > 0 {
			out.WriteByte('?')
			for i, param := range kept {
				if i > 0 {
					out.WriteByte('&')
				}
				out.Write(param)
			}
		}
		out.Write(parts[3])
		return out.Bytes()
	})
}

// Changed compares decoded payloads. Different encodings can represent identical bytes. Preserve an unreadable
// old payload too, since overwriting it would lose the only copy.
func Changed(stored []byte, compression sql.NullString, plain []byte, format string) bool {
	old, err := Decode(stored, compression)
	if err != nil {
		return true
	}
	if bytes.Equal(old, plain) {
		return false
	}
	switch format {
	case "linkedin-export-row-json", "imazing_csv_json":
		// Older importers wrote the same CSV fields in arbitrary map order.
		var previous, current map[string]string
		return json.Unmarshal(old, &previous) != nil || json.Unmarshal(plain, &current) != nil || !maps.Equal(previous, current)
	case discordRawFormat:
		previous, current := jsontext.Value(bytes.Clone(old)), jsontext.Value(bytes.Clone(plain))
		if previous.Canonicalize() != nil || current.Canonicalize() != nil {
			return true
		}
		return !bytes.Equal(stripSignatureParams(discordSignedLinkRE, previous, "ex", "is", "hm"),
			stripSignatureParams(discordSignedLinkRE, current, "ex", "is", "hm"))
	default:
		return mediaPayloadChanged(old, plain, format)
	}
}
