package draftlint

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/vector/preprocess"
)

var placeholder = regexp.MustCompile(`\{\{[\pL_][\pL\pN_]*\}\}|\{[\pL_][\pL\pN_]*\}|\[(?:TODO|TBD|(?i:your name|name|company)|(?i:insert)[^\]\r\n]*)\]|<[A-Z][A-Z_]+>|\b(?:FIRST_NAME|LAST_NAME|COMPANY_NAME|XXX)\b|\bTODO:`)

func Check(in Input) Result {
	var r Result
	scan := in.Body
	if in.Channel == "email" {
		scan = preprocess.MaskDraftReplyQuotes(scan)
	}
	authored := in.Body
	if in.Kind == "reply" {
		// A reply whose text is all quoted history has nothing authored;
		// other kinds may legitimately start lines with ">".
		authored = scan
	}
	if strings.TrimSpace(authored) == "" && in.Kind != "forward" {
		r.Warnings = append(r.Warnings, Warning{Code: CodeEmptyBody, Severity: "error", Message: "The draft has no authored body text."})
	}
	runes := 0
	offset := 0
	for _, loc := range placeholder.FindAllStringIndex(scan, -1) {
		match := in.Body[loc[0]:loc[1]]
		switch strings.ToLower(match) {
		case "[your name]", "[name]", "[company]":
			// Allow indexing expressions and Markdown links.
			prev, _ := utf8.DecodeLastRuneInString(scan[:loc[0]])
			index := 'a' <= prev && prev <= 'z' || 'A' <= prev && prev <= 'Z' || '0' <= prev && prev <= '9'
			if index || strings.HasPrefix(scan[loc[1]:], "(") {
				continue
			}
		}
		start := runes + utf8.RuneCountInString(in.Body[offset:loc[0]])
		end := start + utf8.RuneCountInString(in.Body[loc[0]:loc[1]])
		runes, offset = end, loc[1]
		// <URL> and {id} are common in technical text; only clear markers block.
		severity := "error"
		if match == "XXX" || match == "TODO:" || strings.HasPrefix(match, "<") || strings.HasPrefix(match, "{") && !strings.HasPrefix(match, "{{") {
			severity = "warn"
		}
		r.Warnings = append(r.Warnings, Warning{Code: CodeUnresolvedPlaceholder, Severity: severity, Span: &Span{start, end}, Message: "The text contains a template placeholder."})
	}
	if in.Thread != nil {
		checkThread(&r, in)
	}
	return r
}

func checkThread(r *Result, in Input) {
	severity := "error"
	if in.Override {
		severity = "warn"
	}
	if in.Thread.LatestMine {
		r.Warnings = append(r.Warnings, Warning{Code: CodeLatestMessageIsMine, Severity: severity, Message: "The newest visible message in this thread is yours."})
	}
	if in.Thread.CcOnly {
		r.Warnings = append(r.Warnings, Warning{Code: CodeCcOnly, Severity: severity, Message: "You are on Cc but not To on the message you are replying to."})
	}
	if in.Thread.NotAddressed {
		r.Warnings = append(r.Warnings, Warning{Code: CodeNotAddressed, Severity: severity, Message: "The visible chat history shows no mention of you or direct reply to you on this message."})
	}
	if in.Thread.Partial != "" {
		severity = "warn"
		if in.Strict {
			severity = "error"
		}
		r.Warnings = append(r.Warnings, Warning{Code: CodeThreadCheckPartial, Severity: severity, Message: "The thread check was partial. Could not verify " + in.Thread.Partial + "."})
	}
}
