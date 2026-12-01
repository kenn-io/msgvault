package personfacts

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type InstructionKind string

const (
	InstructionKindAddressAs     InstructionKind = "address_as"
	InstructionKindPreferChannel InstructionKind = "prefer_channel"
	InstructionKindAvoidChannel  InstructionKind = "avoid_channel"
	InstructionKindAvoidAddress  InstructionKind = "avoid_address"
	InstructionKindTiming        InstructionKind = "timing"
	InstructionKindFormat        InstructionKind = "format"
	InstructionKindTopic         InstructionKind = "topic"
	InstructionKindOther         InstructionKind = "other"
)

type InstructionStatus string

const (
	InstructionStatusActive     InstructionStatus = "active"
	InstructionStatusSuperseded InstructionStatus = "superseded"
	InstructionStatusExpired    InstructionStatus = "expired"
	InstructionStatusRevoked    InstructionStatus = "revoked"
	InstructionStatusRejected   InstructionStatus = "rejected"
)

type InstructionReviewState string

const (
	InstructionReviewNone     InstructionReviewState = "none"
	InstructionReviewUnsure   InstructionReviewState = "unsure"
	InstructionReviewConflict InstructionReviewState = "conflict"
	InstructionReviewMerged   InstructionReviewState = "merged"
	InstructionReviewSplit    InstructionReviewState = "split"
)

type InstructionOrigin string

const (
	InstructionOriginOwner InstructionOrigin = "owner"
)

type InstructionAction string

const (
	InstructionActionPropose    InstructionAction = "propose"
	InstructionActionConfirm    InstructionAction = "confirm"
	InstructionActionReject     InstructionAction = "reject"
	InstructionActionUnsure     InstructionAction = "unsure"
	InstructionActionEdit       InstructionAction = "edit"
	InstructionActionRevoke     InstructionAction = "revoke"
	InstructionActionExpire     InstructionAction = "expire"
	InstructionActionSupersede  InstructionAction = "supersede"
	InstructionActionMergeMoved InstructionAction = "merge_moved"
	InstructionActionSplitMoved InstructionAction = "split_moved"
)

type InstructionChannel string

const (
	InstructionChannelEmail    InstructionChannel = "email"
	InstructionChannelPhone    InstructionChannel = "phone"
	InstructionChannelSMS      InstructionChannel = "sms"
	InstructionChannelChat     InstructionChannel = "chat"
	InstructionChannelInPerson InstructionChannel = "in_person"
)

// NormalizeInstructionText is the version-one instruction identity normalizer.
func NormalizeInstructionText(s string) string {
	// Canonicalize inverse case-fold mappings to lowercase after folding.
	s = strings.ToLower(norm.NFKC.String(cases.Fold().String(norm.NFKC.String(s))))
	return strings.TrimRight(strings.Join(strings.Fields(s), " "), " .,;:!?")
}

func InstructionKey(kind InstructionKind, scopeKey, valueText, text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("instr-norm-v1\x00"+string(kind)+"\x00"+scopeKey+"\x00"+NormalizeInstructionText(valueText)+"\x00"+NormalizeInstructionText(text))))
}

func (k InstructionKind) Valid() bool {
	switch k {
	case InstructionKindAddressAs, InstructionKindPreferChannel, InstructionKindAvoidChannel, InstructionKindAvoidAddress, InstructionKindTiming, InstructionKindFormat, InstructionKindTopic, InstructionKindOther:
		return true
	default:
		return false
	}
}
func SingleValuedInstructionKind(k InstructionKind) bool {
	return k == InstructionKindAddressAs || k == InstructionKindPreferChannel
}
func (c InstructionChannel) Valid() bool {
	switch c {
	case InstructionChannelEmail, InstructionChannelPhone, InstructionChannelSMS, InstructionChannelChat, InstructionChannelInPerson:
		return true
	default:
		return false
	}
}

type InstructionText struct {
	Kind                                    InstructionKind
	ScopeKey, ScopeAddress, ValueText, Text string
	ValidFrom                               time.Time
	ValidUntil                              *time.Time
}

type InstructionValidationError struct{ Field, Reason string }

func (e *InstructionValidationError) Error() string { return e.Field + ": " + e.Reason }

func ValidateInstructionText(in InstructionText) *InstructionValidationError {
	fail := func(field, reason string) *InstructionValidationError {
		return &InstructionValidationError{Field: field, Reason: reason}
	}
	if !in.Kind.Valid() {
		return fail("kind", "unknown-kind")
	}
	if strings.ContainsRune(in.Text, 0) || strings.ContainsRune(in.ValueText, 0) {
		return fail("text", "nul-character")
	}
	text := strings.TrimSpace(norm.NFKC.String(in.Text))
	normalizedLength := utf8.RuneCountInString(NormalizeInstructionText(text))
	if n := utf8.RuneCountInString(text); n < 1 || n > 280 || normalizedLength < 1 || normalizedLength > 280 {
		return fail("text", "text-length")
	}
	if strings.ContainsAny(in.Text, ";\n\r\u2028\u2029") || strings.ContainsAny(text, ";\n\r\u2028\u2029") {
		return fail("text", "multiple-statements")
	}
	value := strings.TrimSpace(in.ValueText)
	if (in.Kind == InstructionKindAddressAs || in.Kind == InstructionKindPreferChannel || in.Kind == InstructionKindAvoidChannel) && value == "" {
		return fail("value", "value-required")
	}
	if utf8.RuneCountInString(value) > 64 {
		return fail("value", "value-length")
	}
	if (in.Kind == InstructionKindPreferChannel || in.Kind == InstructionKindAvoidChannel) && !InstructionChannel(value).Valid() {
		return fail("value", "unknown-channel")
	}
	if in.Kind == InstructionKindAvoidAddress && (in.ScopeKey == "" || in.ScopeAddress == "") {
		return fail("contact_point_id", "scope-required")
	}
	if in.ValidUntil != nil {
		if !in.ValidUntil.After(in.ValidFrom) {
			return fail("valid_until", "validity-order")
		}
		if in.ValidUntil.Sub(in.ValidFrom) > 183*24*time.Hour {
			return fail("valid_until", "valid-until-too-far")
		}
	}
	return nil
}

type InstructionState struct {
	Status      InstructionStatus
	ReviewState InstructionReviewState
	Origin      InstructionOrigin
	Confirmed   bool
}

var ErrInstructionTransition = errors.New("instruction transition is not allowed")

func NextInstructionState(cur InstructionState, action InstructionAction, owner bool) (InstructionState, error) {
	if !owner || cur.Status != InstructionStatusActive {
		return cur, ErrInstructionTransition
	}
	next := cur
	switch action {
	case InstructionActionConfirm:
		next.ReviewState = InstructionReviewNone
		next.Confirmed = true
	case InstructionActionReject:
		next.Status = InstructionStatusRejected
		next.ReviewState = InstructionReviewNone
	case InstructionActionUnsure:
		next.ReviewState = InstructionReviewUnsure
	case InstructionActionRevoke:
		next.Status = InstructionStatusRevoked
		next.ReviewState = InstructionReviewNone
	default:
		return cur, ErrInstructionTransition
	}
	return next, nil
}
