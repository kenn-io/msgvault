package meetingimport

import (
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NormalizeRecorderSource applies the shared recorder registration contract.
func NormalizeRecorderSource(source Source) (Source, error) {
	normalized, err := normalizeSource(source)
	if err != nil {
		return source, err
	}
	if strings.IndexFunc(normalized.Identifier, unicode.IsControl) >= 0 {
		return source, errors.New("source identifier contains control characters")
	}
	return normalized, nil
}

// DecodeRecorderJSON enforces the common recorder envelope limit and strict JSON.
func DecodeRecorderJSON[T any](reader io.Reader, limit int64, malformed, tooLarge error) (out T, err error) {
	if limit <= 0 {
		return out, tooLarge
	}
	if limit > MaxRequestBytes {
		limit = MaxRequestBytes
	}
	if reader == nil {
		return out, malformed
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return out, malformed
	}
	if int64(len(data)) > limit {
		return out, tooLarge
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &out, json.RejectUnknownMembers(true)) != nil {
		return out, malformed
	}
	return out, nil
}

// OnlyRecordErrors reports whether err holds nothing but per-record failures.
// A joined error passes only when every child does, so a size-cap failure on
// one track cannot hide an authentication or transport failure on another.
func OnlyRecordErrors(err error, recordErrors ...error) bool {
	if err == nil {
		return false
	}
	//nolint:errorlint // Walks wrapped and joined errors explicitly.
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		matched := false
		for _, child := range e.Unwrap() {
			if child == nil {
				continue
			}
			if !OnlyRecordErrors(child, recordErrors...) {
				return false
			}
			matched = true
		}
		return matched
	case interface{ Unwrap() error }:
		if matchesAnyTarget(err, recordErrors) {
			return true
		}
		if cause := e.Unwrap(); cause != nil {
			return OnlyRecordErrors(cause, recordErrors...)
		}
	}
	return matchesAnyTarget(err, recordErrors)
}

func matchesAnyTarget(err error, targets []error) bool {
	isErr, hasIs := err.(interface{ Is(target error) bool })
	for _, target := range targets {
		//nolint:errorlint // Checks the current node before OnlyRecordErrors walks its unwrapped cause.
		if target != nil && (err == target || (hasIs && isErr.Is(target))) {
			return true
		}
	}
	return false
}
