// Package kataissues creates Kata issues that quote exact archive evidence
// and adds evidence to existing issues.
package kataissues

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/kataevidence"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/taskclient"
)

var (
	ErrInvalidRequest      = errors.New("invalid Kata issue request")
	ErrIdempotencyConflict = errors.New("idempotency key was used with a different request")
	ErrIssueDeleted        = errors.New("the issue this key filed was deleted in Kata or is not visible to this credential")
	ErrEvidenceLimit       = errors.New("evidence exceeds the request limit")
	ErrUnsupportedEvidence = errors.New("issue evidence metadata is not supported")
	ErrIssueChanged        = errors.New("kata issue kept changing")
	ErrIssueFull           = errors.New("kata issue quotes too many passages")
	ErrOutsideProject      = errors.New("kata issue is outside the configured project")
)

// RequestMetadataKey records the hash of the request that created an issue,
// so a retry under the same key can tell a replay from a different request.
const RequestMetadataKey = "msgvault.request"

type Archive interface {
	ArchiveUIDContext(ctx context.Context) (string, error)
}

// legacyArchive is implemented by archives that can locally map between
// historical pre-redaction citations and archive-redacted references without
// writing raw identifiers or unkeyed hashes to Kata.
type legacyArchive interface {
	RedactKataReference(ctx context.Context, ref kataevidence.Reference) (kataevidence.Reference, bool, error)
	LegacyKataReference(ctx context.Context, ref kataevidence.Reference) (kataevidence.Reference, bool, error)
}

type Kata interface {
	CreateTaskReused(ctx context.Context, project, idempotencyKey string, create taskclient.KataCreate) (taskclient.KataTask, bool, error)
	GetTask(ctx context.Context, project, taskID string) (taskclient.KataTask, error)
	FindActionTask(ctx context.Context, project, action string) (taskclient.KataTask, bool, error)
	FindMetadataTasks(ctx context.Context, project, key string, limit int) ([]taskclient.KataTask, error)
	MutateMetadataKey(ctx context.Context, project, taskID, key string, previous, value any) (taskclient.KataTask, error)
	AddComment(ctx context.Context, project, taskID, idempotencyKey, body string) error
}

type Evidence interface {
	ResolveAround(ctx context.Context, ref kataevidence.Reference, around int) (kataevidence.Resolution, error)
}

type Service struct {
	Archive  Archive
	Kata     Kata
	Evidence Evidence
	People   personagenda.IdentityStore
	Project  string
}

type CreateInput struct {
	Title    string                   `json:"title"`
	Brief    string                   `json:"brief"`
	List     string                   `json:"list"`
	PersonID *int64                   `json:"person_id,omitzero"`
	Evidence []kataevidence.Reference `json:"evidence"`
}

// Result reports whether this call created the issue or found the one an
// earlier request under the same key created.
type Result struct {
	Issue    taskclient.KataTask
	Replayed bool
}

const maxLinkAttempts = 3

// MaxIssuePassages bounds the passages one issue quotes. At 1,000 runes of up
// to 4 bytes each plus its metadata entry, each passage adds about 5 KB to the
// issue Kata returns, so 64 stays well under the 1 MiB response limit.
const MaxIssuePassages = 64

// MaxIssueEntries bounds the evidence IDs one issue records, counting the
// extra IDs re-synced sources give passages it already quotes.
const MaxIssueEntries = 4 * MaxIssuePassages

// Create files one issue per Idempotency-Key. The issue carries a marker
// derived from the key, so a retry finds it in Kata (open or closed) before
// sending anything, even after Kata's own replay window has passed.
func (s *Service) Create(ctx context.Context, key string, input CreateInput) (Result, error) {
	rawInput := input
	input, err := normalizeCreate(input)
	if err != nil {
		return Result{}, err
	}
	hash := requestHash(input)
	archive, err := s.archiveUID(ctx)
	if err != nil {
		return Result{}, err
	}
	// The marker doubles as Kata's Idempotency-Key, so concurrent identical
	// creates also collapse into one issue inside Kata.
	marker := kataevidence.Digest("msgvault.kata.create-marker.v1", archive, key)
	existing, found, err := s.Kata.FindActionTask(ctx, s.Project, marker)
	if err != nil {
		return Result{}, err
	}
	if found {
		return s.replay(ctx, existing, input, hash)
	}
	metadata := map[string]any{taskclient.ActionMetadataKey: marker, RequestMetadataKey: hash}
	if input.PersonID != nil {
		uids, err := personagenda.PersonUIDs(ctx, s.People, *input.PersonID)
		if err != nil {
			return Result{}, err
		}
		metadata[personagenda.PersonMetadataKey], metadata[personagenda.ListMetadataKey] = uids[0], input.List
	}
	quotes, err := s.resolve(ctx, input.Evidence)
	if err != nil {
		return Result{}, err
	}
	if replayed, ok, err := s.findLegacyWebRetry(ctx, archive, key, rawInput, input, quotes, hash); err != nil || ok {
		return replayed, err
	}
	metadata[EvidenceMetadataKey] = Envelope{Version: 1, Entries: entriesOf(quotes)}
	issue, reused, err := s.Kata.CreateTaskReused(ctx, s.Project, marker, taskclient.KataCreate{Title: input.Title, Body: renderBody(input.Brief, firstOfEachPassage(quotes)), Metadata: metadata})
	if errors.Is(err, taskclient.ErrConflict) {
		return s.createConflict(ctx, marker, input, hash, taskclient.ErrorCode(err))
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Issue: issue, Replayed: reused}, nil
}

// createConflict reads Kata's refusal of a create. A key Kata already holds
// names the issue it filed, unless that issue was since deleted and no lookup
// returns it; any other conflict is Kata rejecting the request itself.
func (s *Service) createConflict(ctx context.Context, marker string, input CreateInput, hash, code string) (Result, error) {
	switch code {
	case "idempotency_deleted":
		return Result{}, ErrIssueDeleted
	case "idempotency_mismatch":
		existing, found, err := s.Kata.FindActionTask(ctx, s.Project, marker)
		switch {
		case err != nil:
			return Result{}, err
		case found:
			return s.replay(ctx, existing, input, hash)
		}
		return Result{}, ErrIssueDeleted
	}
	return Result{}, fmt.Errorf("%w: Kata refused the issue (%s)", taskclient.ErrRequestRejected, code)
}

// replay returns the issue this key filed when it was filed for the same
// request, and otherwise names it in a conflict.
func (s *Service) replay(ctx context.Context, existing taskclient.KataTask, input CreateInput, hash string) (Result, error) {
	recorded, _ := existing.Metadata[RequestMetadataKey].(string)
	if recorded == hash {
		return Result{Issue: existing, Replayed: true}, nil
	}
	matched, err := s.matchesLegacyRequest(ctx, existing, input, recorded)
	if err != nil {
		return Result{}, err
	}
	if matched {
		return Result{Issue: existing, Replayed: true}, nil
	}
	return Result{Issue: existing}, ErrIdempotencyConflict
}

func isLegacyReference(ref kataevidence.Reference) bool {
	return !kataevidence.IsRedactedIdentity(ref.SourceIdentifier) || !kataevidence.IsRedactedIdentity(ref.SourceMessageID)
}

// matchesLegacyRequest checks whether an issue created before source redaction
// was filed for the same request as input, matching each redacted reference
// locally against the historical references already recorded on existing.
func (s *Service) matchesLegacyRequest(ctx context.Context, existing taskclient.KataTask, input CreateInput, recorded string) (bool, error) {
	if recorded == "" {
		return false, nil
	}
	legacy, ok := s.Archive.(legacyArchive)
	if !ok {
		return false, nil
	}
	rawEnvelope, ok := existing.Metadata[EvidenceMetadataKey]
	if !ok {
		return false, nil
	}
	envelope, err := parseEnvelope(rawEnvelope)
	if err != nil {
		return false, err
	}
	byRedactedLocation := make(map[string]kataevidence.Reference, len(envelope.Entries))
	for _, entry := range envelope.Entries {
		if !isLegacyReference(entry.Reference) {
			continue
		}
		redacted, hasSecret, err := legacy.RedactKataReference(ctx, entry.Reference)
		if err != nil {
			return false, err
		}
		if !hasSecret {
			return false, nil
		}
		byRedactedLocation[kataevidence.PassageLocation(redacted)] = entry.Reference
	}
	if len(byRedactedLocation) == 0 {
		return false, nil
	}
	legacyInput := input
	legacyInput.Evidence = make([]kataevidence.Reference, len(input.Evidence))
	for i, ref := range input.Evidence {
		legacyRef, found := byRedactedLocation[kataevidence.PassageLocation(ref)]
		if !found {
			return false, nil
		}
		legacyInput.Evidence[i] = legacyRef
	}
	return requestHash(legacyInput) == recorded, nil
}

// findLegacyWebRetry matches an unsalted Web UI retry whose retryKey changed
// because Prepare now returns redacted passage IDs, reusing the historical
// issue instead of filing a duplicate.
func (s *Service) findLegacyWebRetry(ctx context.Context, archive, key string, rawInput, input CreateInput, quotes []quotation, hash string) (Result, bool, error) {
	if !strings.HasPrefix(key, "web-") {
		return Result{}, false, nil
	}
	legacy, ok := s.Archive.(legacyArchive)
	if !ok {
		return Result{}, false, nil
	}
	currentPassages := make([]string, len(quotes))
	for i, q := range quotes {
		currentPassages[i] = q.Passage
	}
	if key != webRetryKey(rawInput.Title, rawInput.Brief, rawInput.List, currentPassages) {
		return Result{}, false, nil
	}
	legacyPassages := make([]string, len(quotes))
	for i, q := range quotes {
		legacyRef, matched, err := legacy.LegacyKataReference(ctx, q.Reference)
		if err != nil {
			return Result{}, false, err
		}
		if !matched {
			return Result{}, false, nil
		}
		legacyPassages[i] = kataevidence.PassageID(legacyRef, q.Snapshot)
	}
	legacyKey := webRetryKey(rawInput.Title, rawInput.Brief, rawInput.List, legacyPassages)
	if legacyKey == "" || legacyKey == key {
		return Result{}, false, nil
	}
	legacyMarker := kataevidence.Digest("msgvault.kata.create-marker.v1", archive, legacyKey)
	existing, found, err := s.Kata.FindActionTask(ctx, s.Project, legacyMarker)
	if err != nil || !found {
		return Result{}, false, err
	}
	replayed, err := s.replay(ctx, existing, input, hash)
	if err != nil {
		return Result{}, false, err
	}
	return replayed, true, nil
}

func webRetryKey(title, brief, list string, passages []string) string {
	sorted := slices.Clone(passages)
	slices.Sort(sorted)
	data, err := json.Marshal([]any{title, brief, list, sorted, ""})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("web-%016x%016x", fnv1a64(data, 0xcbf29ce484222325), fnv1a64(data, 0x84222325cbf29ce4))
}

func fnv1a64(data []byte, seed uint64) uint64 {
	hash := seed
	for _, b := range data {
		hash = (hash ^ uint64(b)) * 0x100000001b3
	}
	return hash
}

// Link adds evidence to an existing issue. A guarded metadata write records
// each new passage first, marked pending with its quote, so provenance never
// depends on a comment landing and the cap counts it. Comments then quote the
// pending passages, and a second guarded write clears the marks. Any later
// Link to the issue posts and clears every still-pending passage. The comment key is the issue, passage and body, so a retry within
// Kata's 7-day replay window reuses the comment. Repeating a link changes nothing.
func (s *Service) Link(ctx context.Context, issueRef string, evidence []kataevidence.Reference) (taskclient.KataTask, error) {
	refs, err := canonicalReferences(evidence)
	if err != nil {
		return taskclient.KataTask{}, err
	}
	// Writes stay in the configured project, the scope --allow-kata-writes
	// grants, even when the credential reaches others. An issue moved to
	// another project takes new evidence there through Kata itself.
	project, issueRef, err := s.splitRef(issueRef)
	if err != nil {
		return taskclient.KataTask{}, err
	}
	if project != s.Project {
		return taskclient.KataTask{}, ErrOutsideProject
	}
	resolved := map[string]quotation{}
	for range maxLinkAttempts {
		current, envelope, err := s.issueEvidence(ctx, project, issueRef)
		if err != nil {
			return taskclient.KataTask{}, err
		}
		// passageOf holds every recorded evidence ID's passage; recorded marks
		// every passage the issue already quotes.
		passageOf, recorded := map[string]string{}, map[string]bool{}
		for _, entry := range envelope.Entries {
			passageOf[entry.ID], recorded[entry.Passage] = entry.Passage, true
		}
		var missing []kataevidence.Reference
		for _, ref := range refs {
			id := kataevidence.ID(ref)
			if _, ok := resolved[id]; !ok && passageOf[id] == "" {
				missing = append(missing, ref)
			}
		}
		quotes, err := s.resolve(ctx, missing)
		if err != nil {
			return taskclient.KataTask{}, err
		}
		for _, quote := range quotes {
			resolved[quote.ID] = quote
		}
		// A reference to a passage already quoted, such as one prepared again
		// after a re-sync, is recorded without a comment so a retry of the
		// same request recognizes it without reading the source. A historical
		// pre-redaction entry quoting the exact same passage is left untouched
		// with no new entry or comment.
		var entries []Entry
		added := 0
		for _, ref := range refs {
			id := kataevidence.ID(ref)
			if passageOf[id] != "" {
				continue
			}
			quote := resolved[id]
			alreadyQuoted, err := s.matchesLegacyPassage(ctx, envelope.Entries, quote)
			if err != nil {
				return taskclient.KataTask{}, err
			}
			if alreadyQuoted {
				passageOf[id], recorded[quote.Passage] = quote.Passage, true
				continue
			}
			entry := quote.Entry
			if !recorded[quote.Passage] {
				entry.Pending = &Pending{Quote: quote.Snapshot, Label: quote.Label}
				added++
			}
			passageOf[id], recorded[quote.Passage] = quote.Passage, true
			entries = append(entries, entry)
		}
		if len(entries) > 0 {
			if len(envelope.Entries)+len(entries) > MaxIssueEntries || added > 0 && distinctPassages(envelope.Entries)+added > MaxIssuePassages {
				// The passages already pending still get their comments.
				if _, err := s.postPending(ctx, project, current); err != nil {
					return taskclient.KataTask{}, err
				}
				return taskclient.KataTask{}, ErrIssueFull
			}
			merged := Envelope{Version: 1, Entries: append(slices.Clone(envelope.Entries), entries...)}
			// Guarding only the evidence key lets unrelated edits land between attempts.
			updated, err := s.Kata.MutateMetadataKey(ctx, project, current.UID, EvidenceMetadataKey, current.Metadata[EvidenceMetadataKey], merged)
			if guardFailed(err) {
				continue
			}
			if err != nil {
				return taskclient.KataTask{}, rejectedWrite(err)
			}
			current = updated
		}
		return s.postPending(ctx, project, current)
	}
	return taskclient.KataTask{}, ErrIssueChanged
}

// matchesLegacyPassage reports whether envelope already records a pre-redaction
// citation for the exact same passage and quoted text as quote.
func (s *Service) matchesLegacyPassage(ctx context.Context, entries []Entry, quote quotation) (bool, error) {
	legacy, ok := s.Archive.(legacyArchive)
	if !ok {
		return false, nil
	}
	wantLocation := kataevidence.PassageLocation(quote.Reference)
	for _, entry := range entries {
		if !isLegacyReference(entry.Reference) {
			continue
		}
		redacted, hasSecret, err := legacy.RedactKataReference(ctx, entry.Reference)
		if err != nil {
			return false, err
		}
		if !hasSecret {
			return false, nil
		}
		if kataevidence.PassageLocation(redacted) == wantLocation && kataevidence.PassageID(entry.Reference, quote.Snapshot) == entry.Passage {
			return true, nil
		}
	}
	return false, nil
}

// Citing scans recent issues and returns matches oldest first, with a flag when the list may be incomplete.
func (s *Service) Citing(ctx context.Context, keys []string, limit int) ([]taskclient.KataTask, bool, error) {
	const maxCandidates = 500
	candidates, err := s.Kata.FindMetadataTasks(ctx, s.Project, EvidenceMetadataKey, maxCandidates+1)
	incomplete := errors.Is(err, taskclient.ErrResponseTooLarge)
	if incomplete {
		// Twenty issues fit under 16 MiB within msgvault's per-issue producer bound.
		candidates, err = s.Kata.FindMetadataTasks(ctx, s.Project, EvidenceMetadataKey, 20)
	}
	if err != nil {
		return nil, false, err
	}
	if len(candidates) > maxCandidates {
		candidates, incomplete = candidates[:maxCandidates], true
	}
	var issues []taskclient.KataTask
	for _, candidate := range candidates {
		envelope, err := parseEnvelope(candidate.Metadata[EvidenceMetadataKey])
		if err != nil {
			incomplete = true
			continue
		}
		for _, entry := range envelope.Entries {
			if slices.ContainsFunc(kataevidence.SourceKeys(entry.Reference), func(key string) bool { return slices.Contains(keys, key) }) {
				issues = append(issues, candidate)
				break
			}
		}
	}
	slices.Reverse(issues)
	if len(issues) > limit {
		return issues[:limit], true, nil
	}
	return issues, incomplete, nil
}

// splitRef returns the project and issue a ref names. A qualified ref names
// its project, such as an issue moved after filing; Kata decides whether the
// caller may reach it.
func (s *Service) splitRef(issueRef string) (string, string, error) {
	if named, short, qualified := strings.Cut(strings.TrimSpace(issueRef), "#"); qualified {
		if named == "" {
			return "", "", taskclient.ErrInvalidRef
		}
		return named, short, nil
	}
	return s.Project, issueRef, nil
}

// issueEvidence reads an issue and the evidence it records.
func (s *Service) issueEvidence(ctx context.Context, project, issueRef string) (taskclient.KataTask, Envelope, error) {
	current, err := s.Kata.GetTask(ctx, project, issueRef)
	if errors.Is(err, taskclient.ErrWrongProject) && project != s.Project {
		return taskclient.KataTask{}, Envelope{}, taskclient.ErrNotFound
	}
	if err != nil {
		return taskclient.KataTask{}, Envelope{}, err
	}
	envelope := Envelope{Version: 1}
	if value, ok := current.Metadata[EvidenceMetadataKey]; ok {
		if envelope, err = parseEnvelope(value); err != nil {
			return taskclient.KataTask{}, Envelope{}, err
		}
	}
	return current, envelope, nil
}

// postPending posts the comment each pending passage on the issue still owes,
// in the order the entries were added, then clears their marks, so a link that
// failed partway is finished by the next one. Each clear is computed from the same snapshot its
// guard compares, so another link's entries survive it.
func (s *Service) postPending(ctx context.Context, project string, current taskclient.KataTask) (taskclient.KataTask, error) {
	for range maxLinkAttempts {
		value, ok := current.Metadata[EvidenceMetadataKey]
		if !ok {
			return current, nil
		}
		envelope, err := parseEnvelope(value)
		if err != nil {
			return taskclient.KataTask{}, err
		}
		cleared := slices.Clone(envelope.Entries)
		done, changed := map[string]bool{}, false
		for i, entry := range cleared {
			if entry.Pending == nil {
				continue
			}
			if !done[entry.Passage] {
				// Keying on the body too sends a new key when a label changed
				// between attempts, rather than a conflict that blocks the retry.
				body := renderQuote(quotation{Entry: entry, Snapshot: entry.Pending.Quote, Label: entry.Pending.Label})
				// Kata refuses a used key whose request changed, such as under a
				// new actor, so a mismatch means this comment already landed.
				err := s.Kata.AddComment(ctx, project, current.UID, kataevidence.Digest("msgvault.kata.comment.v1", current.UID, entry.Passage, body), body)
				if err != nil && taskclient.ErrorCode(err) != "idempotency_mismatch" {
					return taskclient.KataTask{}, err
				}
				done[entry.Passage] = true
			}
			cleared[i].Pending, changed = nil, true
		}
		if !changed {
			return current, nil
		}
		updated, err := s.Kata.MutateMetadataKey(ctx, project, current.UID, EvidenceMetadataKey, current.Metadata[EvidenceMetadataKey], Envelope{Version: 1, Entries: cleared})
		if !guardFailed(err) {
			return updated, rejectedWrite(err)
		}
		if current, _, err = s.issueEvidence(ctx, project, current.UID); err != nil {
			return taskclient.KataTask{}, err
		}
	}
	return taskclient.KataTask{}, ErrIssueChanged
}

// guardFailed reports whether a guarded metadata write lost to another edit,
// the one conflict worth reading the issue again for.
func guardFailed(err error) bool {
	return errors.Is(err, taskclient.ErrConflict) && taskclient.ErrorCode(err) == "metadata_guard_failed"
}

// rejectedWrite reports any other conflict as Kata refusing the write.
func rejectedWrite(err error) error {
	if errors.Is(err, taskclient.ErrConflict) {
		return fmt.Errorf("%w: Kata refused the evidence (%s)", taskclient.ErrRequestRejected, taskclient.ErrorCode(err))
	}
	return err
}

// firstOfEachPassage quotes each passage once even when several references cite it.
func firstOfEachPassage(quotes []quotation) []quotation {
	seen := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(quotes), func(quote quotation) bool {
		duplicate := seen[quote.Passage]
		seen[quote.Passage] = true
		return duplicate
	})
}

// distinctPassages counts the passages entries quote; several evidence IDs
// can share one.
func distinctPassages(entries []Entry) int {
	seen := map[string]bool{}
	for _, entry := range entries {
		seen[entry.Passage] = true
	}
	return len(seen)
}

func (s *Service) archiveUID(ctx context.Context) (string, error) {
	archive, err := s.Archive.ArchiveUIDContext(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", kataevidence.ErrArchiveUnavailable, err)
	}
	return archive, nil
}

func (s *Service) resolve(ctx context.Context, refs []kataevidence.Reference) ([]quotation, error) {
	quotes := make([]quotation, 0, len(refs))
	for _, ref := range refs {
		resolved, err := s.Evidence.ResolveAround(ctx, ref, 0)
		if err != nil {
			return nil, err
		}
		switch resolved.State {
		case kataevidence.Available:
		case kataevidence.Changed:
			return nil, kataevidence.ErrChanged
		case kataevidence.Failed:
			return nil, kataevidence.ErrFailed
		case kataevidence.Unprocessed:
			return nil, kataevidence.ErrUnprocessed
		case kataevidence.Unsupported:
			return nil, kataevidence.ErrUnsupported
		default:
			return nil, kataevidence.ErrUnavailable
		}
		quotes = append(quotes, quotation{ID: resolved.Evidence.ID, Passage: resolved.Evidence.Passage, Reference: resolved.Evidence.Reference,
			Snapshot: resolved.Evidence.Excerpt, Label: label(resolved.Evidence.Display)})
	}
	return quotes, nil
}

func entriesOf(quotes []quotation) []Entry {
	entries := make([]Entry, len(quotes))
	for i, quote := range quotes {
		entries[i] = quote.Entry
	}
	return entries
}

func normalizeCreate(input CreateInput) (CreateInput, error) {
	input.Title = strings.TrimSpace(input.Title)
	input.Brief = strings.TrimSpace(input.Brief)
	if input.Title == "" || !boundedText(input.Title, maxTitleChars) || !boundedText(input.Brief, maxBriefChars) {
		return CreateInput{}, ErrInvalidRequest
	}
	// A list names a section of a person's agenda, so it needs the person.
	if input.PersonID != nil && *input.PersonID < 1 || input.PersonID == nil && strings.TrimSpace(input.List) != "" {
		return CreateInput{}, ErrInvalidRequest
	}
	list, err := personagenda.NormalizeList(input.List)
	if err != nil {
		return CreateInput{}, ErrInvalidRequest
	}
	input.List = list
	input.Evidence, err = canonicalReferences(input.Evidence)
	return input, err
}

// canonicalReferences caps each request, not the issue's total, so a retry
// can always record a comment an earlier attempt already posted. It drops
// repeated evidence IDs and keeps the caller's order, which the issue body and
// comments follow; requestHash sorts for itself.
func canonicalReferences(refs []kataevidence.Reference) ([]kataevidence.Reference, error) {
	if len(refs) < 1 || len(refs) > kataevidence.MaxReferences {
		return nil, ErrEvidenceLimit
	}
	seen := make(map[string]bool, len(refs))
	result := make([]kataevidence.Reference, 0, len(refs))
	var docbankIDs []string
	for _, ref := range refs {
		canonical, err := kataevidence.Canonicalize(ref)
		if err != nil {
			return nil, err
		}
		if !kataevidence.IsRedactedIdentity(canonical.SourceIdentifier) || !kataevidence.IsRedactedIdentity(canonical.SourceMessageID) {
			return nil, kataevidence.ErrInvalidReference
		}
		if id := kataevidence.ID(canonical); !seen[id] {
			seen[id] = true
			result = append(result, canonical)
			if canonical.Kind == "docbank_rendition" {
				docbankIDs = append(docbankIDs, id)
			}
		}
	}
	if err := kataevidence.CheckDocbankLimit(docbankIDs); err != nil {
		return nil, err
	}
	return result, nil
}

// requestHash identifies a create by its fields and where each citation
// sits, so a retry after a re-sync still matches the request that filed the
// issue.
func requestHash(input CreateInput) string {
	passages := make([]string, len(input.Evidence))
	for i, ref := range input.Evidence {
		passages[i] = kataevidence.PassageLocation(ref)
	}
	slices.Sort(passages)
	person := ""
	if input.PersonID != nil {
		person = strconv.FormatInt(*input.PersonID, 10)
	}
	return kataevidence.Digest("msgvault.kata.create-request.v1", append([]string{input.Title, input.Brief, input.List, person}, passages...)...)
}
