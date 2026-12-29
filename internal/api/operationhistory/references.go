package operationhistory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/operations"
)

const (
	maxOperationTokenPayloadBytes = 16 * 1024
	maxOperationArchiveUIDBytes   = 1024
)

var (
	errInvalidOperationRunReference = errors.New("invalid operation run reference")
	errInvalidOperationCursor       = errors.New("invalid operation history cursor")
)

type operationRunReferencePayload struct {
	Kind     operations.Kind         `json:"kind"`
	IDType   operations.StableIDType `json:"id_type"`
	IntID    *int64                  `json:"int_id,omitzero" nullable:"false"`
	StringID *string                 `json:"string_id,omitzero" nullable:"false"`
}

type operationCursorPayload struct {
	Timestamp          string                  `json:"t"`
	Kind               operations.Kind         `json:"k"`
	IDType             operations.StableIDType `json:"it"`
	IntID              *int64                  `json:"i,omitzero" nullable:"false"`
	StringID           *string                 `json:"s,omitzero" nullable:"false"`
	FilterHash         string                  `json:"f"`
	MembershipRevision int64                   `json:"r"`
	AvailableKinds     []operations.Kind       `json:"ak"`
	UnavailableKinds   []operations.Kind       `json:"uk"`
}

type CursorBinding struct {
	Position           operations.Position
	MembershipRevision int64
	AvailableKinds     []operations.Kind
	UnavailableKinds   []operations.Kind
}

func (codec Codec) EncodeRunReference(
	ctx context.Context, id operations.StableID, archiveUID string,
) (string, error) {
	if err := id.Validate(); err != nil {
		return "", fmt.Errorf("encode operation run reference: %w", err)
	}
	if err := ValidateArchiveUID(archiveUID); err != nil {
		return "", fmt.Errorf("encode operation run reference: %w", err)
	}
	payload := operationRunReferencePayload{Kind: id.Kind(), IDType: id.Type()}
	switch id.Type() {
	case operations.StableIDInt64:
		value, ok := id.Int64()
		if !ok {
			return "", errors.New("encode operation run reference: numeric ID is unavailable")
		}
		payload.IntID = &value
	case operations.StableIDText:
		value, ok := id.Text()
		if !ok {
			return "", errors.New("encode operation run reference: text ID is unavailable")
		}
		payload.StringID = &value
	default:
		return "", errors.New("encode operation run reference: unsupported ID type")
	}
	return codec.seal(ctx, archiveUID, payload)
}

func (codec Codec) DecodeRunReference(
	ctx context.Context, raw string, archiveUID string,
) (operations.StableID, error) {
	if err := ValidateArchiveUID(archiveUID); err != nil {
		return operations.StableID{}, invalidOperationRunReference(err)
	}
	decoded, err := codec.open(ctx, archiveUID, raw)
	if err != nil {
		return operations.StableID{}, invalidOperationRunReference(err)
	}
	var payload operationRunReferencePayload
	fields, err := decodeStrictOperationObject(decoded, &payload, operationRunReferenceFieldAllowed)
	if err != nil {
		return operations.StableID{}, invalidOperationRunReference(err)
	}
	id, err := operationStableID(payload.Kind, payload.IDType,
		payload.IntID, operationFieldPresent(fields, "int_id"),
		payload.StringID, operationFieldPresent(fields, "string_id"))
	if err != nil {
		return operations.StableID{}, invalidOperationRunReference(err)
	}
	return id, nil
}

func (codec Codec) EncodeCursor(
	ctx context.Context, binding CursorBinding, filter Filter, archiveUID string,
) (string, error) {
	if err := binding.validate(filter); err != nil {
		return "", fmt.Errorf("encode operation cursor: %w", err)
	}
	if err := filter.validate(); err != nil {
		return "", fmt.Errorf("encode operation cursor: %w", err)
	}
	if err := ValidateArchiveUID(archiveUID); err != nil {
		return "", fmt.Errorf("encode operation cursor: %w", err)
	}
	payload := operationCursorPayload{
		Timestamp:          binding.Position.StartedAt.Format(time.RFC3339Nano),
		Kind:               binding.Position.ID.Kind(),
		IDType:             binding.Position.ID.Type(),
		FilterHash:         operationFilterFingerprint(filter),
		MembershipRevision: binding.MembershipRevision,
		AvailableKinds:     append([]operations.Kind{}, binding.AvailableKinds...),
		UnavailableKinds:   append([]operations.Kind{}, binding.UnavailableKinds...),
	}
	switch binding.Position.ID.Type() {
	case operations.StableIDInt64:
		value, _ := binding.Position.ID.Int64()
		payload.IntID = &value
	case operations.StableIDText:
		value, _ := binding.Position.ID.Text()
		payload.StringID = &value
	default:
		return "", errors.New("encode operation cursor: unsupported ID type")
	}
	return codec.seal(ctx, archiveUID, payload)
}

func (codec Codec) decodeCursor(
	ctx context.Context, raw string, filter Filter, archiveUID string,
) (CursorBinding, error) {
	if err := filter.validate(); err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	if err := ValidateArchiveUID(archiveUID); err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	decoded, err := codec.open(ctx, archiveUID, raw)
	if err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	var payload operationCursorPayload
	fields, err := decodeStrictOperationObject(decoded, &payload, operationCursorFieldAllowed)
	if err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	for _, required := range []string{"t", "k", "it", "f", "r", "ak", "uk"} {
		if !operationFieldPresent(fields, required) {
			return CursorBinding{}, invalidOperationCursor(
				fmt.Errorf("required cursor field %q is missing", required))
		}
	}
	if payload.AvailableKinds == nil || payload.UnavailableKinds == nil {
		return CursorBinding{}, invalidOperationCursor(
			errors.New("operation cursor kind sets must be arrays"))
	}
	if !validOperationFilterHash(payload.FilterHash) || payload.FilterHash != operationFilterFingerprint(filter) {
		return CursorBinding{}, invalidOperationCursor(errors.New("filter binding does not match"))
	}
	startedAt, err := time.Parse(time.RFC3339Nano, payload.Timestamp)
	if err != nil || startedAt.Location() != time.UTC ||
		startedAt.Format(time.RFC3339Nano) != payload.Timestamp {
		return CursorBinding{}, invalidOperationCursor(
			errors.New("timestamp must be canonical RFC3339 UTC"))
	}
	id, err := operationStableID(payload.Kind, payload.IDType,
		payload.IntID, operationFieldPresent(fields, "i"),
		payload.StringID, operationFieldPresent(fields, "s"))
	if err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	binding := CursorBinding{
		Position:           operations.Position{StartedAt: startedAt, ID: id},
		MembershipRevision: payload.MembershipRevision,
		AvailableKinds:     slices.Clone(payload.AvailableKinds),
		UnavailableKinds:   slices.Clone(payload.UnavailableKinds),
	}
	if err := binding.validate(filter); err != nil {
		return CursorBinding{}, invalidOperationCursor(err)
	}
	return binding, nil
}

func (binding CursorBinding) validate(filter Filter) error {
	if err := binding.Position.Validate(); err != nil {
		return err
	}
	if !filter.allows(binding.Position.ID.Kind()) {
		return errors.New("operation cursor position kind is outside the filter")
	}
	if binding.MembershipRevision < 0 {
		return errors.New("operation cursor membership revision is negative")
	}
	if err := validateOperationCursorKinds(binding.AvailableKinds); err != nil {
		return fmt.Errorf("available kinds: %w", err)
	}
	if err := validateOperationCursorKinds(binding.UnavailableKinds); err != nil {
		return fmt.Errorf("unavailable kinds: %w", err)
	}
	if !slices.Contains(binding.AvailableKinds, binding.Position.ID.Kind()) {
		return errors.New("operation cursor position kind is unavailable")
	}
	for _, kind := range binding.AvailableKinds {
		if slices.Contains(binding.UnavailableKinds, kind) {
			return errors.New("operation cursor kind is both available and unavailable")
		}
	}
	return nil
}

func validateOperationCursorKinds(kinds []operations.Kind) error {
	for index, kind := range kinds {
		if err := kind.Validate(); err != nil {
			return err
		}
		if index > 0 && kinds[index-1] >= kind {
			return errors.New("operation cursor kinds must be sorted and unique")
		}
	}
	return nil
}

func operationStableID(
	kind operations.Kind, idType operations.StableIDType,
	intID *int64, intPresent bool, stringID *string, stringPresent bool,
) (operations.StableID, error) {
	if err := kind.Validate(); err != nil {
		return operations.StableID{}, err
	}
	if err := idType.Validate(); err != nil {
		return operations.StableID{}, err
	}
	if intPresent == stringPresent {
		return operations.StableID{}, errors.New("operation token must carry exactly one stable ID")
	}
	switch idType {
	case operations.StableIDInt64:
		if !intPresent || intID == nil || stringPresent {
			return operations.StableID{}, errors.New("operation numeric token has the wrong ID field")
		}
		return operations.NewInt64ID(kind, *intID)
	case operations.StableIDText:
		if !stringPresent || stringID == nil || intPresent {
			return operations.StableID{}, errors.New("operation text token has the wrong ID field")
		}
		return operations.NewTextID(kind, *stringID)
	default:
		return operations.StableID{}, errors.New("operation token has an unsupported ID type")
	}
}

// decodeStrictOperationObject rejects duplicate and unknown fields and
// requires exactly one top-level JSON object. json.Decoder alone permits
// duplicate object names, so the first pass checks names before the typed pass.
func decodeStrictOperationObject(
	encoded []byte, target any, allowed func(string) bool,
) (map[string]struct{}, error) {
	if !utf8.Valid(encoded) {
		return nil, errors.New("operation token payload must be valid UTF-8")
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(encoded))
	token, err := decoder.ReadToken()
	if err != nil {
		return nil, err
	}
	if token.Kind() != '{' {
		return nil, errors.New("operation token payload must be an object")
	}
	seen := make(map[string]struct{})
	for decoder.PeekKind() != '}' && decoder.PeekKind() != ']' && decoder.PeekKind() != 0 {
		nameToken, tokenErr := decoder.ReadToken()
		if tokenErr != nil {
			return nil, tokenErr
		}
		name, ok := nameToken.String(), nameToken.Kind() == '"'
		if !ok {
			return nil, errors.New("operation token object key is invalid")
		}
		if _, duplicate := seen[name]; duplicate {
			return nil, fmt.Errorf("operation token field %q is duplicated", name)
		}
		if !allowed(name) {
			return nil, fmt.Errorf("operation token field %q is not allowed", name)
		}
		seen[name] = struct{}{}
		var value jsontext.Value
		if err := json.UnmarshalDecode(decoder, &value); err != nil {
			return nil, err
		}
	}
	if _, err := decoder.ReadToken(); err != nil {
		return nil, err
	}
	if err := requireOperationJSONEOF(decoder); err != nil {
		return nil, err
	}

	typed := jsontext.NewDecoder(bytes.NewReader(encoded), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(typed, target); err != nil {
		return nil, err
	}
	if err := requireOperationJSONEOF(typed); err != nil {
		return nil, err
	}
	return seen, nil
}

func operationRunReferenceFieldAllowed(name string) bool {
	switch name {
	case "kind", "id_type", "int_id", "string_id":
		return true
	default:
		return false
	}
}

func operationCursorFieldAllowed(name string) bool {
	switch name {
	case "t", "k", "it", "i", "s", "f", "r", "ak", "uk":
		return true
	default:
		return false
	}
}

func operationFieldPresent(fields map[string]struct{}, name string) bool {
	_, present := fields[name]
	return present
}

func requireOperationJSONEOF(decoder *jsontext.Decoder) error {
	var trailing any
	if err := json.UnmarshalDecode(decoder, &trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("operation token payload has trailing JSON")
		}
		return err
	}
	return nil
}

func ValidateArchiveUID(value string) error {
	if value == "" || strings.TrimSpace(value) != value || !utf8.ValidString(value) ||
		len(value) > maxOperationArchiveUIDBytes {
		return errors.New("operation cursor archive UID must be nonempty, canonical, and bounded")
	}
	return nil
}

func validOperationFilterHash(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func invalidOperationRunReference(cause error) error {
	return fmt.Errorf("%w: %w", errInvalidOperationRunReference, cause)
}

func invalidOperationCursor(cause error) error {
	return errors.Join(errInvalidOperationCursor,
		apiwire.NewParamError("cursor", fmt.Sprintf("operation history cursor is invalid: %v", cause)))
}
