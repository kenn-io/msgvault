package apiwire

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxPageSize is the hard upper bound for any paginated endpoint.
const MaxPageSize = 500

// ParamError marks an invalid query-parameter value. Handlers translate it into
// a uniform 400 that names the parameter and the expected format so a client
// typo surfaces as a clear rejection instead of a silently ignored filter.
type ParamError struct {
	Param   string
	message string
}

func (e *ParamError) Error() string { return e.message }

func NewParamError(param, message string) *ParamError {
	return &ParamError{Param: param, message: message}
}

// RejectBadParam writes a 400 for an invalid query parameter, using the
// parameter-specific error code (invalid_<param>) when err is a ParamError.
func RejectBadParam(w http.ResponseWriter, err error) {
	if pe, ok := errors.AsType[*ParamError](err); ok {
		WriteError(w, http.StatusBadRequest, "invalid_"+pe.Param, pe.message)
		return
	}
	WriteError(w, http.StatusBadRequest, "invalid_parameter", err.Error())
}

// HTTPErrorFromParam adapts a ParamError into an *HTTPError for handlers
// that surface errors through WriteHTTPError. It preserves the
// parameter-specific error code so the response envelope matches RejectBadParam.
func HTTPErrorFromParam(err error) *HTTPError {
	if pe, ok := errors.AsType[*ParamError](err); ok {
		return NewHTTPError(http.StatusBadRequest, "invalid_"+pe.Param, pe.message)
	}
	return NewHTTPError(http.StatusBadRequest, "invalid_parameter", err.Error())
}

// QueryInt parses an integer query parameter. ok is false when the parameter is
// absent; a present but non-numeric value returns a ParamError.
func QueryInt(r *http.Request, name string) (value int, ok bool, err error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, false, nil
	}
	value, convErr := strconv.Atoi(raw)
	if convErr != nil {
		return 0, false, NewParamError(name,
			fmt.Sprintf("query parameter %q must be an integer, got %q", name, raw))
	}
	return value, true, nil
}

// QueryInt64 parses a 64-bit integer query parameter. ok is false when absent;
// a present but non-numeric value returns a ParamError.
func QueryInt64(r *http.Request, name string) (value int64, ok bool, err error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, false, nil
	}
	value, convErr := strconv.ParseInt(raw, 10, 64)
	if convErr != nil {
		return 0, false, NewParamError(name,
			fmt.Sprintf("query parameter %q must be an integer, got %q", name, raw))
	}
	return value, true, nil
}

// QueryInt64s parses a repeated or comma-separated 64-bit integer query
// parameter. ok is false when absent; a present empty or non-numeric element
// returns a ParamError rather than silently widening the requested scope.
func QueryInt64s(r *http.Request, name string) (values []int64, ok bool, err error) {
	rawValues, ok := r.URL.Query()[name]
	if !ok {
		return nil, false, nil
	}
	for _, raw := range rawValues {
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			value, convErr := strconv.ParseInt(part, 10, 64)
			if convErr != nil {
				return nil, false, NewParamError(name,
					fmt.Sprintf("query parameter %q must contain only integers, got %q", name, part))
			}
			values = append(values, value)
		}
	}
	return values, true, nil
}

// QueryBool parses a boolean query parameter. ok is false when absent; a
// present but unparseable value returns a ParamError.
func QueryBool(r *http.Request, name string) (value bool, ok bool, err error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return false, false, nil
	}
	value, convErr := strconv.ParseBool(raw)
	if convErr != nil {
		return false, false, NewParamError(name,
			fmt.Sprintf("query parameter %q must be a boolean, got %q", name, raw))
	}
	return value, true, nil
}

// QueryFloat parses a floating-point query parameter. An absent parameter
// returns 0; a present but non-numeric value returns a ParamError.
func QueryFloat(r *http.Request, name string) (float64, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, nil
	}
	value, convErr := strconv.ParseFloat(raw, 64)
	if convErr != nil {
		return 0, NewParamError(name,
			fmt.Sprintf("query parameter %q must be a number, got %q", name, raw))
	}
	return value, nil
}

// QueryDate parses an RFC3339 or YYYY-MM-DD date parameter, normalized to UTC.
// ok is false when the parameter is absent; a present but unparseable value
// returns a ParamError.
func QueryDate(r *http.Request, name string) (value time.Time, ok bool, err error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return time.Time{}, false, nil
	}
	value, parseErr := ParseTime(raw)
	if parseErr != nil {
		return time.Time{}, false, NewParamError(name,
			fmt.Sprintf("query parameter %q must be an RFC3339 or YYYY-MM-DD date, got %q", name, raw))
	}
	return value, true, nil
}

// EnumParamError builds a ParamError listing the accepted values for an enum
// parameter.
func EnumParamError(name, raw string, allowed []string) *ParamError {
	return NewParamError(name,
		fmt.Sprintf("query parameter %q must be one of %s, got %q",
			name, strings.Join(allowed, ", "), raw))
}

func ParseTime(value string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse API time %q: %w", value, err)
	}
	return t.UTC(), nil
}
