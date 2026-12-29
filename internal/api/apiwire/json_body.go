package apiwire

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

const JSONMediaType = "application/json"

// enforceRequestMediaType checks body-bearing unsafe requests against the
// operation's declared request media types. Parameters such as charset and
// multipart boundary are allowed. Bodyless requests pass unchanged.
func enforceRequestMediaType(content map[string]*huma.MediaType, next http.HandlerFunc) http.HandlerFunc {
	message := "Content-Type must be " + strings.Join(slices.Sorted(maps.Keys(content)), " or ")
	return func(w http.ResponseWriter, r *http.Request) {
		if !IsSafeMethod(r.Method) && r.ContentLength != 0 {
			mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if _, allowed := content[mediaType]; err != nil || !allowed {
				WriteError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", message)
				return
			}
		}
		next(w, r)
	}
}

// RequireSingleJSONValue verifies no second JSON value follows the one dec
// already decoded, rejecting bodies like `{"a":1}{"b":2}` where a decoder
// would silently act on the first value only. code preserves each route's
// error-code idiom ("invalid_request", "invalid_json", ...).
func RequireSingleJSONValue(w http.ResponseWriter, dec *jsontext.Decoder, code string) bool {
	if err := json.UnmarshalDecode(dec, &struct{}{}); !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, code,
			"request body must contain exactly one JSON value")
		return false
	}
	return true
}

func IsSafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

func IsJSONNull(value jsontext.Value) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}

// DecodeEntityRequest decodes a strict single-object JSON body, labelling
// errors with the entity kind so an organization request never reports a
// person decoding failure.
func DecodeEntityRequest(w http.ResponseWriter, r *http.Request, target any, entity string) bool {
	_, ok := DecodeEntityRequestFields(w, r, target, entity)
	return ok
}

func DecodeEntityRequestFields(
	w http.ResponseWriter, r *http.Request, target any, entity string,
) (map[string]jsontext.Value, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request")
		return nil, false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, target); err != nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request: "+err.Error())
		return nil, false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, "bad_request",
			capitalizeASCII(entity)+" request must contain one JSON object")
		return nil, false
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request")
		return nil, false
	}
	return fields, true
}

func capitalizeASCII(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}

// DecodeBoundedRequest decodes a single JSON value up to the supplied byte limit.
func DecodeBoundedRequest(w http.ResponseWriter, r *http.Request, target any, message string, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := jsontext.NewDecoder(r.Body, json.RejectUnknownMembers(true))
	if err := json.UnmarshalDecode(decoder, target); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid_request", message)
		return false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		WriteError(w, http.StatusBadRequest, "invalid_request", "Agenda request must contain exactly one JSON value")
		return false
	}
	return true
}
