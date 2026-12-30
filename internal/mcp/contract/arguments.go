package contract

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const MaxJSONSafeInteger = float64(9007199254740991)

const (
	MaxLimit         = 1000
	ArgQuery         = "query"
	ArgLimit         = "limit"
	ArgCursor        = "cursor"
	ArgPersonID      = "person_id"
	ArgETag          = "etag"
	ArgParticipantID = "participant_id"
	ArgMode          = "mode"
	ArgMessageID     = "message_id"
	ArgAfter         = "after"
	ArgBefore        = "before"
	ArgAccount       = "account"
	ArgOffset        = "offset"
	ArgLength        = "length"
	ArgSourceMsgID   = "source_message_id"
	ArgSourceID      = "source_id"
	ArgThreadID      = "thread_id"
	ArgMinScore      = "min_score"
	ArgRerank        = "rerank"
	ArgMaxChars      = "max_chars"
	ArgAttachmentID  = "attachment_id"
	ArgDestination   = "destination"
	ArgFrom          = "from"
	ArgGroupBy       = "group_by"
	ArgDomains       = "domains"
	ArgSender        = "sender"
	ArgList          = "list"
)

// GetIDArg extracts a required positive integer ID from the arguments map.
func GetIDArg(args map[string]any, key string) (int64, error) {
	v, ok := args[key].(float64)
	if !ok {
		return 0, fmt.Errorf("%s parameter is required", key)
	}
	if v != math.Trunc(v) || v < 1 || v > math.MaxInt64 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return int64(v), nil
}

// GetDateArg extracts an optional date (YYYY-MM-DD) from the arguments map.
func GetDateArg(args map[string]any, key string) (*time.Time, error) {
	v, ok := args[key].(string)
	if !ok || v == "" {
		return nil, nil //nolint:nilnil // absent optional arg is not an error
	}
	t, err := time.Parse("2006-01-02", v)
	if err != nil {
		return nil, fmt.Errorf("invalid %s date %q: expected YYYY-MM-DD", key, v)
	}
	return &t, nil
}

// IntArg extracts a non-negative integer from args without the MaxLimit clamp
// used by LimitArg. It reads unbounded non-negative integers such as
// pagination and body offsets.
func IntArg(args map[string]any, key string, def int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	if math.IsNaN(v) || v < 0 || math.IsInf(v, 1) || v > float64(math.MaxInt) {
		return def
	}
	return int(v)
}

// LimitArg extracts a non-negative integer limit from a map, with a default.
// JSON numbers arrive as float64. Clamps to MaxLimit to prevent excessive
// result sets.
func LimitArg(args map[string]any, key string, def int) int {
	v, ok := args[key].(float64)
	if !ok {
		return def
	}
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if math.IsInf(v, 1) || v > float64(MaxLimit) {
		return MaxLimit
	}
	return int(v)
}

func PositiveInt64Arg(args map[string]any, key string) (int64, error) {
	raw, found := args[key]
	if !found {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 ||
		value >= float64(math.MaxInt64) || math.Trunc(value) != value {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return int64(value), nil
}

func NonnegativeInt64Arg(args map[string]any, key string) (int64, error) {
	raw, found := args[key]
	if !found {
		return 0, nil
	}
	value, ok := raw.(float64)
	if !ok || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 ||
		value >= float64(math.MaxInt64) || value > MaxJSONSafeInteger || math.Trunc(value) != value {
		return 0, fmt.Errorf("%s must be a nonnegative safe integer", key)
	}
	return int64(value), nil
}

func PositiveInt64ArrayArg(args map[string]any, key string) ([]int64, error) {
	raw, found := args[key]
	if !found {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of positive integers", key)
	}
	result := make([]int64, 0, len(values))
	for _, value := range values {
		parsed, err := PositiveInt64Arg(map[string]any{key: value}, key)
		if err != nil {
			return nil, err
		}
		result = append(result, parsed)
	}
	return result, nil
}

func StringArrayArg(args map[string]any, key string) ([]string, error) {
	raw, found := args[key]
	if !found {
		return nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of nonempty strings", key)
	}
	result := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s must be an array of nonempty strings", key)
		}
		result = append(result, text)
	}
	return result, nil
}

var (
	ErrHTTPRequestCanceled = errors.New("http request canceled")
	ErrHTTPRequestDeadline = errors.New("http request deadline exceeded")
)

func StringArgument(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}
