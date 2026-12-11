package daemonclient

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/peoplesweep"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var (
	_ peoplebrowser.PersonBriefReader = (*PeopleBrowser)(nil)
	_ peoplebrowser.PersonBriefWriter = (*PeopleBrowser)(nil)
)

// personBriefNotFoundCode is the daemon's answer for a person with no current
// brief version. It is a missing optional resource, not a failed read.
const personBriefNotFoundCode = "person_brief_not_found"

// GetPersonBrief reads one person's current brief version. A person who has no
// version yet returns a nil brief and no error, so the profile and the People
// browser render without one. Every other daemon failure propagates.
func (b *PeopleBrowser) GetPersonBrief(
	ctx context.Context, personID int64,
) (*peoplebrowser.PersonBrief, error) {
	if personID < 1 {
		return nil, errors.New("person ID must be positive")
	}
	resp, err := APIResponse(b.engine.store,
		func(client *apiclient.Client) (*generated.GetPersonBriefResp, error) {
			return client.GetPersonBriefWithResponse(ctx,
				&generated.GetPersonBriefRequestOptions{
					PathParams: &generated.GetPersonBriefPath{ID: personID},
				})
		})
	if err != nil {
		if absentPersonBrief(err) {
			return nil, nil //nolint:nilnil // a person with no current version has no brief and no failure
		}
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("get person brief: empty response")
	}
	return PersonBriefFromGenerated(*resp.JSON200), nil
}

// SetPersonBriefEnrollment replaces a person's brief enrollment. Track adds the
// tracking row enrollment requires in the same daemon transaction; without it
// an untracked person is refused.
func (b *PeopleBrowser) SetPersonBriefEnrollment(
	ctx context.Context, personID int64, enrolled, track bool,
) (*peoplebrowser.PersonBriefEnrollment, error) {
	if personID < 1 {
		return nil, errors.New("person ID must be positive")
	}
	resp, err := APIResponse(b.engine.store,
		func(client *apiclient.Client) (*generated.SetPersonBriefEnrollmentResp, error) {
			return client.SetPersonBriefEnrollmentWithResponse(ctx,
				&generated.SetPersonBriefEnrollmentRequestOptions{
					PathParams: &generated.SetPersonBriefEnrollmentPath{ID: personID},
					Body:       &generated.SetPersonBriefEnrollmentBody{Enrolled: enrolled, Track: &track},
				})
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("set person brief enrollment: empty response")
	}
	return &peoplebrowser.PersonBriefEnrollment{
		PersonID: resp.JSON200.PersonID, Enrolled: resp.JSON200.Enrolled,
		EnabledAt: copyTime(resp.JSON200.EnabledAt), Actor: resp.JSON200.Actor,
	}, nil
}

// GeneratePersonBrief runs one manual, forced brief attempt for a person and
// answers only when the attempt has finished. A non-empty runID names the run:
// a repeat with the same ID returns that run's result instead of spending
// provider budget again.
func (b *PeopleBrowser) GeneratePersonBrief(
	ctx context.Context, personID int64, runID string,
) (*peoplebrowser.PersonBriefRun, error) {
	if personID < 1 {
		return nil, errors.New("person ID must be positive")
	}
	var body *generated.GeneratePersonBriefBody
	if runID != "" {
		named, err := uuid.Parse(runID)
		if err != nil {
			return nil, fmt.Errorf("run ID must be a UUID: %w", err)
		}
		body = &generated.GeneratePersonBriefBody{RunID: &named}
	}
	resp, err := APIResponse(b.engine.store,
		func(client *apiclient.Client) (*generated.GeneratePersonBriefResp, error) {
			return client.GeneratePersonBriefWithResponse(ctx,
				&generated.GeneratePersonBriefRequestOptions{
					PathParams: &generated.GeneratePersonBriefPath{ID: personID},
					Body:       body,
				})
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("generate person brief: empty response")
	}
	return &peoplebrowser.PersonBriefRun{
		RunID: resp.JSON200.RunID, AttemptID: resp.JSON200.AttemptID,
		BriefVersion:      int(resp.JSON200.BriefVersion),
		BriefFailureClass: resp.JSON200.BriefFailureClass,
	}, nil
}

// RejectPersonBrief records the owner's verdict and returns the rejected
// version. A positive version binds the rejection to it: the daemon rejects
// nothing and answers person_brief_version_changed when a newer version
// replaced it. Zero rejects the current version. The reason may be empty.
func (b *PeopleBrowser) RejectPersonBrief(
	ctx context.Context, personID int64, version int, reason string,
) (*peoplebrowser.PersonBrief, error) {
	if personID < 1 {
		return nil, errors.New("person ID must be positive")
	}
	body := generated.RejectPersonBriefBody{Reason: &reason}
	if version > 0 {
		named := int64(version)
		body.Version = &named
	}
	resp, err := APIResponse(b.engine.store,
		func(client *apiclient.Client) (*generated.RejectPersonBriefResp, error) {
			return client.RejectPersonBriefWithResponse(ctx,
				&generated.RejectPersonBriefRequestOptions{
					PathParams: &generated.RejectPersonBriefPath{ID: personID},
					Body:       &body,
				})
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("reject person brief: empty response")
	}
	return PersonBriefFromGenerated(*resp.JSON200), nil
}

// absentPersonBrief reports the daemon's "this person has no current version"
// answer, which is a 404 carrying the brief's own error code. A 404 with any
// other code (an unknown person, for instance) stays a failure.
func absentPersonBrief(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		apiErr.Status == http.StatusNotFound &&
		apiErr.APIErrorCode() == personBriefNotFoundCode
}

// PersonBriefFromGenerated projects the native response into the shared brief model.
func PersonBriefFromGenerated(brief generated.PersonBrief) *peoplebrowser.PersonBrief {
	converted := &peoplebrowser.PersonBrief{
		Version: int(brief.Version), Status: brief.Status, GeneratedAt: brief.GeneratedAt,
		RenderedText: brief.RenderedText, DroppedItemCount: int(brief.DroppedItemCount),
		RejectedAt: copyTime(brief.RejectedAt), RejectedReason: brief.RejectedReason,
	}
	converted.Evidence = make([]peoplebrowser.PersonBriefEvidence, 0, len(brief.Evidence))
	for _, pointer := range brief.Evidence {
		converted.Evidence = append(converted.Evidence, personBriefEvidenceFromGenerated(pointer))
	}
	converted.Sentences = make([]peoplebrowser.PersonBriefSentence, 0, len(brief.Sentences))
	for _, sentence := range brief.Sentences {
		ordinals := make([]int, 0, len(sentence.EvidenceOrdinals))
		for _, ordinal := range sentence.EvidenceOrdinals {
			ordinals = append(ordinals, int(ordinal))
		}
		converted.Sentences = append(converted.Sentences, peoplebrowser.PersonBriefSentence{
			Kind:  peoplebrowser.PersonBriefItemKind(sentence.Kind),
			Index: int(sentence.Index), Text: sentence.Text,
			EvidenceOrdinals: ordinals,
		})
	}
	converted.Items = personBriefItems(brief)
	return converted
}

// personBriefItems projects the stored structure onto flat items in rendering
// order and attaches the archive items each one cites.
//
// The join comes from the daemon: every sentence in the response carries the
// evidence_ordinals of the pointers its own structured item cites, computed
// server-side from the parser's citation order. A sentence and an item share
// the kind and index the renderer stamped on both, so the lookup is exact.
func personBriefItems(brief generated.PersonBrief) []peoplebrowser.PersonBriefItem {
	var output peoplesweep.BriefOutput
	if err := json.Unmarshal(brief.Structured, &output); err != nil {
		return []peoplebrowser.PersonBriefItem{}
	}
	evidence := briefEvidenceByOrdinals(brief)
	items := make([]peoplebrowser.PersonBriefItem, 0,
		1+len(output.Highlights)+len(output.FollowUps)+
			len(output.Appreciations)+len(output.Uncertainties))
	if interaction := output.LastMeaningfulInteraction; interaction != nil {
		items = append(items, peoplebrowser.PersonBriefItem{
			Kind: peoplebrowser.PersonBriefLastInteraction, Index: 0,
			Text:     interaction.Summary,
			Evidence: evidence(peoplebrowser.PersonBriefLastInteraction, 0),
		})
	}
	for index, highlight := range output.Highlights {
		text := highlight.Text
		if highlight.LifeEvent != nil {
			text = personBriefEventText(brief, index, highlight)
		}
		items = append(items, peoplebrowser.PersonBriefItem{
			Kind: peoplebrowser.PersonBriefHighlight, Index: index, Text: text,
			Speaker:  string(highlight.Speaker),
			Evidence: evidence(peoplebrowser.PersonBriefHighlight, index),
		})
	}
	for index, followUp := range output.FollowUps {
		items = append(items, peoplebrowser.PersonBriefItem{
			Kind: peoplebrowser.PersonBriefFollowUp, Index: index, Text: followUp.Question,
			Why:      followUp.Why,
			Evidence: evidence(peoplebrowser.PersonBriefFollowUp, index),
		})
	}
	for index, appreciation := range output.Appreciations {
		items = append(items, peoplebrowser.PersonBriefItem{
			Kind: peoplebrowser.PersonBriefAppreciation, Index: index,
			Text:     appreciation.Text,
			Evidence: evidence(peoplebrowser.PersonBriefAppreciation, index),
		})
	}
	for index, uncertainty := range output.Uncertainties {
		items = append(items, peoplebrowser.PersonBriefItem{
			Kind: peoplebrowser.PersonBriefUncertainty, Index: index, Text: uncertainty.Text,
			Reason:   string(uncertainty.Kind),
			Evidence: evidence(peoplebrowser.PersonBriefUncertainty, index),
		})
	}
	return items
}

// Event details show the same saved state and question as the paragraph. The
// renderer fallback uses stored state too, without consulting the clock.
func personBriefEventText(brief generated.PersonBrief, index int, highlight peoplesweep.BriefHighlight) string {
	for _, sentence := range brief.Sentences {
		if sentence.Kind == string(peoplesweep.BriefSentenceHighlight) && int(sentence.Index) == index && sentence.Text != "" {
			return sentence.Text
		}
	}
	rendered, err := peoplesweep.RenderBrief(peoplesweep.ParsedBrief{
		Output: peoplesweep.BriefOutput{Highlights: []peoplesweep.BriefHighlight{highlight}},
	}, peoplesweep.BriefWindow{})
	if err == nil {
		return rendered.Text
	}
	return highlight.Text
}

// briefEvidenceByOrdinals resolves one structured item's citations from the
// evidence_ordinals the daemon put on the matching sentence.
//
// It stays fail-closed in both directions. A response whose sentences carry no
// ordinals — an older daemon, or a version whose citation order the daemon
// could not account for — yields no per-item evidence at all, so a reader sees
// the brief's whole citation list instead of a guess. An ordinal that names no
// stored pointer is skipped rather than invented.
func briefEvidenceByOrdinals(
	brief generated.PersonBrief,
) func(kind peoplebrowser.PersonBriefItemKind, index int) []peoplebrowser.PersonBriefEvidence {
	type sentenceKey struct {
		kind  peoplebrowser.PersonBriefItemKind
		index int
	}
	ordinals := make(map[sentenceKey][]int64, len(brief.Sentences))
	for _, sentence := range brief.Sentences {
		if len(sentence.EvidenceOrdinals) == 0 {
			continue
		}
		key := sentenceKey{
			kind:  peoplebrowser.PersonBriefItemKind(sentence.Kind),
			index: int(sentence.Index),
		}
		ordinals[key] = sentence.EvidenceOrdinals
	}
	byOrdinal := make(map[int64]generated.PersonBriefEvidencePointer, len(brief.Evidence))
	for _, pointer := range brief.Evidence {
		byOrdinal[pointer.Ordinal] = pointer
	}
	return func(
		kind peoplebrowser.PersonBriefItemKind, index int,
	) []peoplebrowser.PersonBriefEvidence {
		cited := make([]peoplebrowser.PersonBriefEvidence, 0,
			len(ordinals[sentenceKey{kind: kind, index: index}]))
		for _, ordinal := range ordinals[sentenceKey{kind: kind, index: index}] {
			pointer, stored := byOrdinal[ordinal]
			if !stored {
				continue
			}
			cited = append(cited, personBriefEvidenceFromGenerated(pointer))
		}
		if len(cited) == 0 {
			return nil
		}
		return cited
	}
}

func personBriefEvidenceFromGenerated(pointer generated.PersonBriefEvidencePointer) peoplebrowser.PersonBriefEvidence {
	return peoplebrowser.PersonBriefEvidence{
		Ordinal: int(pointer.Ordinal), EvidenceID: pointer.EvidenceID,
		SourceRef: pointer.SourceRef, SourceURL: pointer.SourceURL,
		Directness: pointer.Directness, EventTime: pointer.EventTime,
		Supported: pointer.EvidenceSupported,
	}
}
