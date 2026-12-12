package codegenfix

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRewriteGeneratedValidatorsRepairsKnownGeneratorGaps(t *testing.T) {
	assertions := assert.New(t)
	got, err := RewriteGeneratedValidators([]byte(generatedValidatorFixture()))
	require.NoError(t, err)
	assertions.NotContains(string(got), "if f.Filename != nil")
	assertions.NotContains(string(got), "if f.MimeType != nil")
	assertions.NotContains(string(got), "if p.Filename != nil")
	assertions.NotContains(string(got), "if p.MimeType != nil")
	assertions.NotContains(string(got), "if p.SourceRef != nil")
	assertions.NotContains(string(got), "if m.Filename != nil")
	assertions.NotContains(string(got), "if p.SourceURL != nil")
	assertions.NotContains(string(got), "if p.ContentSha256 != nil")
	assertions.NotContains(string(got), "if p.SourceVersion != nil")
	assertions.NotContains(string(got), "if p.SubjectRef != nil")
	assertions.NotContains(string(got), "if p.Excerpt != nil")
	assertions.Contains(string(got), `typesValidator.Var(e.Grouping, "required,min=1,max=1")`)
	assertions.Contains(string(got), `typesValidator.Var(f.Grouping, "required,min=1,max=1")`)
	assertions.NotContains(string(got), exploreCacheRecoveryActionRequiredValidatorBlock())
	assertions.NotContains(string(got), "typesValidator.Var(e.Excerpt")
	assertions.Contains(string(got), "JSON jsontext.Value")
	assertions.Contains(string(got), "SkipFolders []string `json:\"skip_folders,omitzero\"`")
	assertions.Contains(string(got), dailyNoteDecoyValidatorBlock())
	assertions.Contains(string(got), dailyNotePersonIDsValidatorBlock("gte=1"))
	assertions.NotContains(string(got), dailyNotePersonIDsValidatorBlock("omitempty,gte=1"))
	again, err := RewriteGeneratedValidators(got)
	require.NoError(t, err)
	if !bytes.Equal(got, again) {
		index := firstDifference(got, again)
		start := max(0, index-40)
		leftEnd, rightEnd := min(len(got), index+100), min(len(again), index+100)
		assertions.Failf("validator rewrite is not idempotent", "first difference at byte %d: got=%q again=%q", index, got[start:leftEnd], again[start:rightEnd])
	}
}

func firstDifference(left, right []byte) int {
	for i := range min(len(left), len(right)) {
		if left[i] != right[i] {
			return i
		}
	}
	return min(len(left), len(right))
}

func TestRewriteGeneratedValidatorsAllowsEmptyAndNullableFields(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	got, err := RewriteGeneratedValidators([]byte(generatedValidatorFixture()))
	requirements.NoError(err)
	assertions.NotContains(string(got), `typesValidator.Var(m.MergedIntoChatID, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(m.Network, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(m.NetworkLabel, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(m.ProviderChatID, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(m.TabTitle, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(p.AliasReason, "required")`)
	assertions.NotContains(string(got), `typesValidator.Var(c.DisplayName, "required")`)
	assertions.NotContains(string(got), "RemoteUID string `json:\"remote_uid\" validate:\"required\"`")
	assertions.Contains(string(got), "Address       string `json:\"address\"`\n")
	assertions.Contains(string(got), "DisplayName   string `json:\"display_name\"`\n")
	assertions.Contains(string(got), "End   *time.Time `json:\"end\"`\n\tStart *time.Time `json:\"start\"`\n")
	assertions.NotContains(string(got), `typesValidator.Var(l.Summary, "required")`)
	for _, receiver := range []string{"h", "m"} {
		for _, field := range []string{"From", "Snippet", "Subject"} {
			assertions.NotContains(string(got), `typesValidator.Var(`+receiver+"."+field+`, "required")`)
		}
		assertions.Contains(string(got), `typesValidator.Var(`+receiver+`.Labels, "required")`, "only the listed fields lose their check")
	}
}

func TestRewriteNullableMeetingLinkBoundsRejectsMissingStart(t *testing.T) {
	requirements := require.New(t)
	missing := strings.Replace(generatedValidatorFixture(), "\tStart *time.Time `json:\"start\" validate:\"required\"`\n", "", 1) + "\ntype Other struct { Start *time.Time }\n"
	_, err := RewriteGeneratedValidators([]byte(missing))
	requirements.ErrorContains(err, "MeetingLink.Start")
}

func TestRewriteRunQueryClientPreservesSynchronousResultType(t *testing.T) {
	assert := assert.New(t)
	methods := `type RunQueryClientInterface interface {
	RunQuery(ctx context.Context, options *RunQueryRequestOptions, reqEditors ...runtime.RequestEditorFn) (*RunQueryResponseJSON, error)
}
func (c *Client) RunQuery(ctx context.Context, options *RunQueryRequestOptions, reqEditors ...runtime.RequestEditorFn) (*RunQueryResponseJSON, error) {
	responseParser := func(ctx context.Context, resp *runtime.Response) (*RunQueryResponseJSON, error) {
		if resp.StatusCode != 202 { return nil, nil }
		target := new(RunQueryResponseJSON)
		return target, nil
	}
	return responseParser(ctx, nil)
}
`
	fixture := "package generated\ntype Client struct{}\n" + methods + strings.ReplaceAll(methods, "RunQuery", "RunArchiveQuery")
	got, err := RewriteRunQueryClient([]byte(fixture))
	require.NoError(t, err)
	assert.Equal(2, strings.Count(string(got), "resp.StatusCode != 200"))
	assert.NotContains(string(got), "RunQueryResponseJSON")
	assert.NotContains(string(got), "RunArchiveQueryResponseJSON")
	again, err := RewriteRunQueryClient(got)
	require.NoError(t, err)
	assert.Equal(got, again)
}

func TestRewriteGeneratedValidatorsRejectsMissingGroupingValidator(t *testing.T) {
	_, err := RewriteGeneratedValidators([]byte("package generated\n"))

	require.ErrorContains(t, err, "ExploreGroupsHTTPRequest validator shape changed")
}

func TestRewriteGeneratedValidatorsRejectsChangedDailyNotePersonIDValidator(t *testing.T) {
	oldBlock := dailyNotePersonIDsValidatorBlock("omitempty,gte=1")
	fixture := strings.Replace(
		generatedValidatorFixture(),
		oldBlock,
		strings.Replace(oldBlock, `"omitempty,gte=1"`, `"gt=0"`, 1),
		1,
	)

	_, err := RewriteGeneratedValidators([]byte(fixture))

	require.ErrorContains(t, err, "CreateDailyNoteEntryRequest.PersonIds validator shape changed")
}

func TestRewriteGeneratedValidatorsAcceptsOneFixedDailyNotePersonIDValidator(t *testing.T) {
	oldBlock := dailyNotePersonIDsValidatorBlock("omitempty,gte=1")
	fixedBlock := dailyNotePersonIDsValidatorBlock("gte=1")
	fixture := strings.Replace(generatedValidatorFixture(), oldBlock, fixedBlock, 1)

	got, err := RewriteGeneratedValidators([]byte(fixture))

	require.NoError(t, err)
	assert.Contains(t, string(got), fixedBlock)
}

func TestRewriteGeneratedValidatorsRejectsAmbiguousDailyNotePersonIDValidators(t *testing.T) {
	oldBlock := dailyNotePersonIDsValidatorBlock("omitempty,gte=1")
	fixedBlock := dailyNotePersonIDsValidatorBlock("gte=1")
	for _, test := range []struct {
		name        string
		replacement string
	}{
		{name: "two generated blocks", replacement: oldBlock + oldBlock},
		{name: "generated and fixed blocks", replacement: oldBlock + fixedBlock},
		{name: "two fixed blocks", replacement: fixedBlock + fixedBlock},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := strings.Replace(
				generatedValidatorFixture(),
				oldBlock,
				test.replacement,
				1,
			)

			_, err := RewriteGeneratedValidators([]byte(fixture))

			require.ErrorContains(t, err, "CreateDailyNoteEntryRequest.PersonIds validator shape changed")
		})
	}
}

func generatedValidatorFixture() string {
	return `type Attendee struct {
	Email string
	DisplayName string
}
func (a Attendee) Validate() error {
	return runtime.ConvertValidatorError(typesValidator.Struct(a))
}
type CalendarOccurrence struct {
	StartDate string
	EndDate string
	Subject string
}
func (c CalendarOccurrence) Validate() error {
	var errors runtime.ValidationErrors
	if err := typesValidator.Var(c.StartDate, "required"); err != nil {
		errors = errors.Append("StartDate", err)
	}
	if err := typesValidator.Var(c.EndDate, "required"); err != nil {
		errors = errors.Append("EndDate", err)
	}
	if err := typesValidator.Var(c.Subject, "required"); err != nil {
		errors = errors.Append("Subject", err)
	}
	return errors
}
type MailSyncUpdate struct {
	SkipFolders []string ` + "`json:\"skip_folders,omitempty\"`" + `
}
type AttributeValue struct {
	JSON *struct{}  ` + "`json:\"json,omitempty\"`" + `
}
type ExploreCacheUnavailableResponse struct {
	RecoveryAction string ` + "`json:\"recovery_action\" validate:\"omitempty\"`" + `
}
func (e ExploreCacheUnavailableResponse) Validate() error {
	var errors runtime.ValidationErrors
` + exploreCacheRecoveryActionRequiredValidatorBlock() + `
}
type Evidence struct {
	Excerpt string
}
func (e Evidence) Validate() error {
	var errors runtime.ValidationErrors
	if err := typesValidator.Var(e.Excerpt, "required"); err != nil {
		errors = errors.Append("Excerpt", err)
	}
	return errors
}
type MessageDetail struct {
	TabTitle string
}
func (m MessageDetail) Validate() error {
	var errors runtime.ValidationErrors
	if err := typesValidator.Var(m.TabTitle, "required"); err != nil {
		errors = errors.Append("TabTitle", err)
	}
	return errors
}
func (e ExploreGroupsHTTPRequest) Validate() error {
	var errors runtime.ValidationErrors
}
func (f FileGroupsHTTPRequest) Validate() error {
	var errors runtime.ValidationErrors
}
` + pointerValidatorFixture("FileMetadataResponse", "f") + pointerValidatorFixture("FileSearchRow", "f") +
		pointerValidatorFixture("PersonFileSearchRow", "p") +
		requiredStringPointerValidatorFixture("FileSuggestionRow", "f", "MimeType") +
		requiredStringPointerValidatorFixture("PersonFileSuggestionRow", "p", "MimeType") +
		requiredStringPointerValidatorFixture("CliAccountResponse", "c", "Alias") +
		requiredStringPointerValidatorFixture("MessageRecording", "m", "Filename") +
		requiredStringPointerValidatorFixture("PersonFactEvidence", "p",
			"SourceRef", "SourceURL", "ContentSha256", "SourceVersion", "SubjectRef", "Excerpt") + `
func (c CreateDailyNoteEntryRequest) Validate() error {
	var errors runtime.ValidationErrors
` + dailyNoteDecoyValidatorBlock() + dailyNotePersonIDsValidatorBlock("omitempty,gte=1") + `
}

` + contactRouteEmptyStringValidatorFixture() + contactCandidateEmptyStringValidatorFixture() + cardDAVBindingEmptyRemoteUIDValidatorFixture() +
		loopCounterpartyEmptyStringValidatorFixture() + messageSummaryEmptyStringValidatorFixture()
}

func contactRouteEmptyStringValidatorFixture() string {
	return "type MessagingRoute struct {\n\tMergedIntoChatID string\n\tNetwork          string\n\tNetworkLabel     string\n\tProviderChatID   string\n}\n" +
		"func (m MessagingRoute) Validate() error {\n\tvar errors runtime.ValidationErrors\n" +
		"\tif err := typesValidator.Var(m.MergedIntoChatID, \"required\"); err != nil {\n\t\terrors = errors.Append(\"MergedIntoChatID\", err)\n\t}\n" +
		"\tif err := typesValidator.Var(m.Network, \"required\"); err != nil {\n\t\terrors = errors.Append(\"Network\", err)\n\t}\n" +
		"\tif err := typesValidator.Var(m.NetworkLabel, \"required\"); err != nil {\n\t\terrors = errors.Append(\"NetworkLabel\", err)\n\t}\n" +
		"\tif err := typesValidator.Var(m.ProviderChatID, \"required\"); err != nil {\n\t\terrors = errors.Append(\"ProviderChatID\", err)\n\t}\n\treturn errors\n}\n" +
		"type PersonMessagingRoutesPage struct {\n\tAliasReason string\n}\n" +
		"func (p PersonMessagingRoutesPage) Validate() error {\n\tvar errors runtime.ValidationErrors\n" +
		"\tif err := typesValidator.Var(p.AliasReason, \"required\"); err != nil {\n\t\terrors = errors.Append(\"AliasReason\", err)\n\t}\n\treturn errors\n}\n"
}

func contactCandidateEmptyStringValidatorFixture() string {
	return "type ContactCandidate struct {\n\tDisplayName string\n}\n" +
		"func (c ContactCandidate) Validate() error {\n\tvar errors runtime.ValidationErrors\n" +
		"\tif err := typesValidator.Var(c.DisplayName, \"required\"); err != nil {\n\t\terrors = errors.Append(\"DisplayName\", err)\n\t}\n" +
		"\tif len(errors) == 0 {\n\t\treturn nil\n\t}\n\treturn errors\n}\n"
}

func cardDAVBindingEmptyRemoteUIDValidatorFixture() string {
	return "type CardDAVBinding struct {\n\tRemoteUID string `json:\"remote_uid\" validate:\"required\"`\n}\n" +
		"func (c CardDAVBinding) Validate() error {\n\treturn runtime.ConvertValidatorError(typesValidator.Struct(c))\n}\n"
}

func loopCounterpartyEmptyStringValidatorFixture() string {
	return "type LoopCounterparty struct {\n\tAddress       string `json:\"address\" validate:\"required\"`\n" +
		"\tDisplayName   string `json:\"display_name\" validate:\"required\"`\n\tParticipantID int64  `json:\"participant_id\"`\n}\n" +
		"func (l LoopCounterparty) Validate() error {\n\treturn runtime.ConvertValidatorError(typesValidator.Struct(l))\n}\n" +
		"type MeetingLink struct {\n\tEnd   *time.Time `json:\"end\" validate:\"required\"`\n\tStart *time.Time `json:\"start\" validate:\"required\"`\n}\n" +
		"func (m MeetingLink) Validate() error {\n\treturn runtime.ConvertValidatorError(typesValidator.Struct(m))\n}\n" +
		"type LoopItem struct {\n\tSummary string\n}\n" +
		"func (l LoopItem) Validate() error {\n\tvar errors runtime.ValidationErrors\n" +
		"\tif err := typesValidator.Var(l.Summary, \"required\"); err != nil {\n\t\terrors = errors.Append(\"Summary\", err)\n\t}\n" +
		"\tif len(errors) == 0 {\n\t\treturn nil\n\t}\n\treturn errors\n}\n"
}

func messageSummaryEmptyStringValidatorFixture() string {
	var fixture strings.Builder
	for _, target := range [][2]string{{"HybridSearchItem", "h"}, {"MessageSummary", "m"}} {
		typeName, receiver := target[0], target[1]
		fixture.WriteString("type " + typeName + " struct {\n\tFrom string\n\tLabels []string\n\tSnippet string\n\tSubject string\n}\n" +
			"func (" + receiver + " " + typeName + ") Validate() error {\n\tvar errors runtime.ValidationErrors\n")
		for _, field := range []string{"From", "Labels", "Snippet", "Subject"} {
			fixture.WriteString("\tif err := typesValidator.Var(" + receiver + "." + field + ", \"required\"); err != nil {\n\t\terrors = errors.Append(\"" + field + "\", err)\n\t}\n")
		}
		fixture.WriteString("\tif len(errors) == 0 {\n\t\treturn nil\n\t}\n\treturn errors\n}\n")
	}
	return fixture.String()
}

func exploreCacheRecoveryActionRequiredValidatorBlock() string {
	return `	if err := typesValidator.Var(e.RecoveryAction, "required"); err != nil {
		errors = errors.Append("RecoveryAction", err)
	}
`
}

func dailyNoteDecoyValidatorBlock() string {
	return `	for i, item := range c.RelatedIds {
		if err := typesValidator.Var(item, "omitempty,gte=1"); err != nil {
			errors = errors.Append(fmt.Sprintf("RelatedIds[%d]", i), err)
		}
	}
`
}

func dailyNotePersonIDsValidatorBlock(tag string) string {
	return `	for i, item := range c.PersonIds {
		if err := typesValidator.Var(item, "` + tag + `"); err != nil {
			errors = errors.Append(fmt.Sprintf("PersonIds[%d]", i), err)
		}
	}
`
}

func pointerValidatorFixture(typeName, receiver string) string {
	return `func (` + receiver + ` ` + typeName + `) Validate() error {
	var errors runtime.ValidationErrors
	if ` + receiver + `.Filename != nil {
		if err := typesValidator.Var(` + receiver + `.Filename, "required"); err != nil {
			errors = errors.Append("Filename", err)
		}
	}
	if ` + receiver + `.MimeType != nil {
		if err := typesValidator.Var(` + receiver + `.MimeType, "required"); err != nil {
			errors = errors.Append("MimeType", err)
		}
	}
}
`
}

func requiredStringPointerValidatorFixture(
	typeName, receiver string, fields ...string,
) string {
	var result strings.Builder
	result.WriteString("func (")
	result.WriteString(receiver)
	result.WriteString(" ")
	result.WriteString(typeName)
	result.WriteString(") Validate() error {\n\tvar errors runtime.ValidationErrors\n")
	for _, field := range fields {
		result.WriteString("\tif ")
		result.WriteString(receiver)
		result.WriteString(".")
		result.WriteString(field)
		result.WriteString(" != nil {\n\t\tif err := typesValidator.Var(")
		result.WriteString(receiver)
		result.WriteString(".")
		result.WriteString(field)
		result.WriteString(", \"required\"); err != nil {\n\t\t\terrors = errors.Append(\"")
		result.WriteString(field)
		result.WriteString("\", err)\n\t\t}\n\t}\n")
	}
	result.WriteString("}\n")
	return result.String()
}
