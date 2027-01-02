package matrix

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/logging"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// selectMediaVersion shows one message version. Media is written first and the
// text with its edit pointer last, so an interrupted run repeats the edit.
func (imp *Importer) selectMediaVersion(ctx context.Context, messageID int64, body string, content *event.MessageEventContent, eventType event.Type, metadata []byte, edited bool, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	var download func() error
	if content.MsgType.IsMedia() {
		if err := mediaMutation(ctx, opts, func() error {
			return imp.prepareMedia(ctx, messageID, content, eventType, conversation, opts, sum, &download)
		}); err != nil {
			return err
		}
	} else if err := imp.applyMedia(ctx, messageID, content, eventType, conversation, opts, sum); err != nil {
		return err
	}
	if err := imp.store.ReplaceMessageTextContext(ctx, messageID, body, snippet(body), edited, sql.NullString{String: string(metadata), Valid: true}); err != nil {
		return err
	}
	if download != nil {
		return download()
	}
	return nil
}

// recordMissingMedia records the selected version's media for an archived
// message that has none, which an interrupted write can leave behind.
func (imp *Importer) recordMissingMedia(ctx context.Context, messageID int64, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	recorded, err := imp.existingMediaAttachments(ctx, messageID)
	if err != nil || len(recorded) > 0 {
		return err
	}
	archived, content, selected, err := imp.archivedMediaContent(ctx, messageID)
	if err != nil || !content.MsgType.IsMedia() {
		return err
	}
	if selected.Content == nil && selected.EventID != "" {
		// Older archives saved only the selected edit ID; legacy discovery looks up its media.
		return nil
	}
	return imp.persistMedia(ctx, messageID, content, archived.Type, conversation, opts, sum)
}

// Stickers omit msgtype, so downloads use image content while the occurrence keeps its sticker role.
func mediaContent(evt *event.Event) *event.MessageEventContent {
	content := messageContent(evt)
	if evt.Type != event.EventSticker {
		return content
	}
	image := *content
	if image.MsgType == "" {
		image.MsgType = event.MsgImage
	}
	if image.NewContent != nil && image.NewContent.MsgType == "" {
		replacement := *image.NewContent
		replacement.MsgType = event.MsgImage
		image.NewContent = &replacement
	}
	return &image
}

func pendingMediaOptions(opts ImportOptions) ImportOptions {
	opts.NoMedia = true
	opts.MediaMutation = nil
	return opts
}

// Count archived message rows, including text-only messages, rather than media downloads.
var (
	legacyMediaDiscoveryBudget   = 10_000
	legacyMediaDiscoveryPageSize = 100
)

func (imp *Importer) discoverLegacyMedia(ctx context.Context, sourceID int64, state *SyncState, opts ImportOptions) (bool, error) {
	after := state.MediaDiscoveryAfter
	complete := !state.MediaDiscoveryIncomplete
	for scanned := 0; scanned < legacyMediaDiscoveryBudget; {
		items, err := imp.store.ListMatrixLegacyMediaMessagesContext(ctx, sourceID, after, legacyMediaDiscoveryPageSize, opts.Rooms, opts.ExcludeRooms, opts.MediaPolicy)
		if err != nil {
			return false, err
		}
		if len(items) == 0 {
			state.MediaDiscoveryAfter, state.MediaDiscoveryIncomplete = 0, false
			return complete, nil
		}
		for _, item := range items {
			after = item.MessageID
			scanned++
			archived, content, selected, err := imp.archivedMediaContent(ctx, item.MessageID)
			if err != nil {
				if errors.Is(err, errUnsupportedMediaContentVersion) || errors.Is(err, errReadMediaMetadata) || errors.Is(err, errReadArchivedEvent) {
					return false, err
				}
				logging.FromContext(ctx).Warn("skip unreadable Matrix media event", "message_id", item.MessageID, "error", err)
				continue
			}
			if archived.Type != event.EventMessage && archived.Type != event.EventSticker {
				continue
			}
			if !content.MsgType.IsMedia() && selected.EventID == "" {
				continue
			}
			if selected.Content == nil && selected.EventID != "" {
				// Older archives saved only the selected edit ID, so its content needs one lookup.
				edit, err := imp.runtime.Client.GetEvent(ctx, id.RoomID(item.ChatID), id.EventID(selected.EventID))
				if err != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					var httpErr mautrix.HTTPError
					if errors.Is(err, mautrix.MUnknownToken) || (errors.As(err, &httpErr) && httpErr.IsStatus(http.StatusUnauthorized)) {
						return false, fmt.Errorf("authenticate legacy Matrix edit lookup: %w", err)
					}
					logging.FromContext(ctx).Warn("skip unavailable legacy Matrix edit", "message_id", item.MessageID, "error", err)
					if temporaryMediaError(err) {
						complete = false
					}
					continue
				}
				if edit.Type == event.EventEncrypted {
					if !parseContent(edit) || edit.Content.AsEncrypted().Algorithm != id.AlgorithmMegolmV1 {
						continue
					}
					edit, _, err = imp.runtime.decryptWithIndex(ctx, edit)
					if err != nil {
						complete = false
						continue
					}
				}
				if !parseContent(edit) || !validReplacement(archived, edit) || messageContent(edit).RelatesTo.GetReplaceID() != archived.ID {
					continue
				}
				content = mediaContent(edit).NewContent
				if content == nil {
					continue
				}
				saved, err := imp.mergedMetadata(ctx, item.MessageID, map[string]any{"matrix_media_content": content, "matrix_media_content_version": 1})
				if err != nil {
					return false, err
				}
				if err := mediaMutation(ctx, opts, func() error {
					return imp.store.SetMessageMetadataContext(ctx, item.MessageID, sql.NullString{String: string(saved), Valid: true})
				}); err != nil {
					return false, err
				}
			}
			if !content.MsgType.IsMedia() {
				continue
			}
			conversation := attachmentpolicy.Conversation{Type: item.ConversationType, ParticipantCount: item.ParticipantCount}
			pending := pendingMediaOptions(opts)
			pending.MediaMutation = opts.MediaMutation
			if err := imp.applyMedia(ctx, item.MessageID, content, archived.Type, conversation, pending, &ImportSummary{}); err != nil {
				return false, err
			}
		}
		state.MediaDiscoveryAfter, state.MediaDiscoveryIncomplete = after, !complete
	}
	return false, nil
}

func mediaDiscoveryScope(opts ImportOptions) string {
	exclude := combinedExcludeRooms(opts)
	if len(opts.Rooms) == 0 && len(exclude) == 0 {
		return ""
	}
	filters := [2][]string{slices.Clone(opts.Rooms), slices.Clone(exclude)}
	for i := range filters {
		slices.Sort(filters[i])
		filters[i] = slices.Compact(filters[i])
	}
	encoded := "[" + textutil.JSONStrings(filters[0]...) + "," + textutil.JSONStrings(filters[1]...) + "]"
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(encoded)))
}

// applyMedia reconciles attachments and estimates with the selected content.
func (imp *Importer) applyMedia(ctx context.Context, messageID int64, content *event.MessageEventContent, eventType event.Type, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	if content.MsgType.IsMedia() {
		if err := imp.persistMedia(ctx, messageID, content, eventType, conversation, opts, sum); err != nil {
			return err
		}
	} else {
		return mediaMutation(ctx, opts, func() error {
			existing, err := imp.existingMediaAttachments(ctx, messageID)
			if err != nil || len(existing) == 0 {
				return err
			}
			return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, nil)
		})
	}
	return nil
}

func (imp *Importer) retryArchivedMedia(ctx context.Context, sourceID int64, opts ImportOptions, sum *ImportSummary) error {
	var after int64
	for {
		items, err := imp.store.ListMatrixRetryableAttachmentMessagesContext(ctx, sourceID, after, 100, opts.MediaPolicy)
		if err != nil || len(items) == 0 {
			return err
		}
		for _, item := range items {
			after = item.MessageID
			if !roomIncluded(item.ChatID, opts.Rooms, opts.ExcludeRooms) {
				continue
			}
			conversation := attachmentpolicy.Conversation{Type: item.ConversationType, ParticipantCount: item.ParticipantCount}
			retry, err := imp.shouldRetryMedia(ctx, item.MessageID, conversation, opts)
			if err != nil {
				return err
			}
			if !retry {
				continue
			}
			archived, content, _, err := imp.archivedMediaContent(ctx, item.MessageID)
			if err != nil {
				if errors.Is(err, errUnsupportedMediaContentVersion) || errors.Is(err, errReadMediaMetadata) || errors.Is(err, errReadArchivedEvent) {
					return err
				}
				logging.FromContext(ctx).Warn("skip unreadable Matrix media event", "message_id", item.MessageID, "error", err)
				continue
			}
			if err := imp.applyMedia(ctx, item.MessageID, content, archived.Type, conversation, opts, sum); err != nil {
				return err
			}
		}
	}
}

func (imp *Importer) shouldRetryMedia(ctx context.Context, messageID int64, conversation attachmentpolicy.Conversation, opts ImportOptions) (bool, error) {
	refs, err := imp.existingMediaAttachments(ctx, messageID)
	if err != nil {
		return false, err
	}
	for _, ref := range refs {
		if opts.MediaPolicy.Evaluate(store.MediaConversation(conversation), int64(ref.Size)) != "" {
			if ref.State != attachmentpolicy.StateSkipped && ref.State != attachmentpolicy.StateStored {
				return true, nil
			}
			continue
		}
		if opts.NoMedia || opts.AttachmentsDir == "" || ref.State == attachmentpolicy.StateStored {
			continue
		}
		var metadata matrixMediaMetadata
		backoff := !opts.Full &&
			(ref.State == attachmentpolicy.StatePending || ref.State == attachmentpolicy.StateFailed) &&
			json.Unmarshal([]byte(ref.Metadata), &metadata) == nil && time.Now().Before(metadata.RetryAfter)
		if !backoff {
			return true, nil
		}
	}
	return false, nil
}

type selectedMediaContent struct {
	appliedEdit

	Content *event.MessageEventContent `json:"matrix_media_content"`
}

var errReadMediaMetadata = errors.New("read Matrix media metadata")

func (imp *Importer) archivedMediaContent(ctx context.Context, messageID int64) (*event.Event, *event.MessageEventContent, selectedMediaContent, error) {
	var selected selectedMediaContent
	archived, err := imp.archivedEvent(ctx, messageID)
	if err != nil {
		return nil, nil, selected, err
	}
	metadata, err := imp.store.GetMessageMetadataContext(ctx, messageID)
	if err != nil {
		return nil, nil, selected, fmt.Errorf("%w: %w", errReadMediaMetadata, err)
	}
	if metadata.Valid {
		if err := checkMediaContentVersion([]byte(metadata.String)); err != nil {
			return nil, nil, selected, err
		}
		if err := json.Unmarshal([]byte(metadata.String), &selected); err != nil {
			return nil, nil, selected, err
		}
	}
	content := mediaContent(archived)
	if selected.Content != nil {
		content = selected.Content
	}
	return archived, content, selected, nil
}

func (imp *Importer) existingMediaAttachments(ctx context.Context, messageID int64) (map[string]store.AttachmentRef, error) {
	existing, err := imp.store.MessageMatrixAttachments(ctx, messageID)
	if err != nil {
		return nil, err
	}
	for _, ref := range existing {
		var metadata matrixMediaMetadata
		if json.Unmarshal([]byte(ref.Metadata), &metadata) == nil && strings.HasPrefix(metadata.Input, "sha256:v") && !strings.HasPrefix(metadata.Input, "sha256:v1:") {
			return nil, errors.New("saved Matrix media uses a newer fingerprint format; upgrade msgvault")
		}
	}
	return existing, nil
}

func mediaMutation(ctx context.Context, opts ImportOptions, write func() error) error {
	if opts.MediaMutation != nil {
		return opts.MediaMutation(ctx, write)
	}
	return write()
}

func (imp *Importer) persistMedia(ctx context.Context, messageID int64, content *event.MessageEventContent, eventType event.Type, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	var download func() error
	if err := mediaMutation(ctx, opts, func() error {
		return imp.prepareMedia(ctx, messageID, content, eventType, conversation, opts, sum, &download)
	}); err != nil {
		return err
	}
	if download != nil {
		return download()
	}
	return nil
}

func (imp *Importer) prepareMedia(ctx context.Context, messageID int64, content *event.MessageEventContent, eventType event.Type, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary, download *func() error) error {
	existing, err := imp.existingMediaAttachments(ctx, messageID)
	if err != nil {
		return err
	}
	uri := content.URL
	if content.File != nil {
		uri = content.File.URL
	}
	if uri == "" {
		if len(existing) == 0 {
			return nil
		}
		return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, nil)
	}
	input := matrixMediaInput{URL: string(uri)}
	if content.File != nil {
		input.Key, input.IV = content.File.Key.Key, content.File.InitVector
		input.SHA256, input.Version = content.File.Hashes.SHA256, content.File.Version
		if content.File.Key.Algorithm != "A256CTR" {
			input.Algorithm = &content.File.Key.Algorithm
		}
	}
	canonical, err := json.Marshal(input)
	if err != nil {
		return err
	}
	digest := fmt.Sprintf("sha256:v1:%x", sha256.Sum256(canonical))
	metadata := matrixMediaMetadata{Input: digest}
	var size int64
	var mimeType string
	if content.Info != nil {
		size = max(int64(content.Info.Size), 0)
		mimeType = content.Info.MimeType
	}
	ref := store.AttachmentRef{
		Filename: content.GetFileName(), MimeType: mimeType, Size: int(size),
		SourceAttachmentID: "matrix:" + string(uri), MediaType: strings.TrimPrefix(string(content.MsgType), "m."),
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceProviderExplicit,
		State: attachmentpolicy.StatePending,
	}
	ref.StoragePath = ref.SourceAttachmentID
	ref.SourcePartKey = ref.SourceAttachmentID
	if eventType == event.EventSticker {
		ref.Role = store.AttachmentRoleSticker
	}
	archived, seen := existing[ref.SourceAttachmentID]
	var previous matrixMediaMetadata
	seen = seen && json.Unmarshal([]byte(archived.Metadata), &previous) == nil
	seen = seen && previous.Input == digest
	replace := func() error {
		stored := archived
		if previous.Input == metadata.Input && previous.Attempts == metadata.Attempts && previous.RetryAfter.Equal(metadata.RetryAfter) {
			stored.Metadata = ref.Metadata
		}
		if len(existing) == 1 && stored == ref {
			return nil
		}
		return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref})
	}
	if seen {
		if ref.MimeType == "" {
			ref.MimeType = archived.MimeType
		}
		metadata.Attempts = previous.Attempts
		metadata.RetryAfter = previous.RetryAfter
		if archived.State == attachmentpolicy.StatePending {
			ref.SkipReason = archived.SkipReason
		}
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	ref.Metadata = string(encoded)
	if seen && int64(archived.Size) > size {
		size = int64(archived.Size)
		ref.Size = archived.Size
	}
	if seen && archived.ContentHash != "" && archived.StoragePath != "" {
		// Empty encrypted fields can share a plain-media fingerprint.
		if content.File != nil {
			if err := content.File.PrepareForDecryption(); err != nil {
				return imp.persistMediaFailure(ctx, messageID, ref, metadata, pendingMediaOptions(opts))
			}
		}
		ref.StoragePath = archived.StoragePath
		ref.ContentHash = archived.ContentHash
		ref.Size = archived.Size
		ref.State, ref.SkipReason = attachmentpolicy.StateStored, ""
		return replace()
	}
	if seen && archived.State == attachmentpolicy.StateFailed {
		ref.State, ref.SkipReason = attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure
	}
	if reason := opts.MediaPolicy.Evaluate(store.MediaConversation(conversation), size); reason != "" {
		ref.State, ref.SkipReason = attachmentpolicy.StateSkipped, reason
		return replace()
	}
	if opts.NoMedia || opts.AttachmentsDir == "" || *imp.mediaUnavailable {
		return replace()
	}
	attempt := fmt.Sprintf("%d:%s", messageID, digest)
	if imp.mediaAttempted[attempt] {
		return replace()
	}
	if !opts.Full && time.Now().Before(metadata.RetryAfter) {
		return replace()
	}
	ref.State, ref.SkipReason = attachmentpolicy.StatePending, ""
	if err := replace(); err != nil {
		return err
	}
	imp.mediaAttempted[attempt] = true
	*download = func() error {
		return imp.downloadMedia(ctx, messageID, content, ref, metadata, opts, sum)
	}
	return nil
}

func validMediaServerName(server string) bool {
	if server == "." || server == ".." || !id.ValidateServerName(server) {
		return false
	}
	if strings.HasPrefix(server, "[") {
		address, err := netip.ParseAddr(server[1:strings.IndexByte(server, ']')])
		return err == nil && address.Is6()
	}
	return true
}

func temporaryMediaError(err error) bool {
	var httpErr mautrix.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Response == nil {
		return true
	}
	status := httpErr.Response.StatusCode
	return status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500
}

func (imp *Importer) downloadMedia(ctx context.Context, messageID int64, content *event.MessageEventContent, ref store.AttachmentRef, metadata matrixMediaMetadata, opts ImportOptions, sum *ImportSummary) error {
	uri := content.URL
	if content.File != nil {
		if err := content.File.PrepareForDecryption(); err != nil {
			return imp.persistMediaFailure(ctx, messageID, ref, metadata, opts)
		}
		uri = content.File.URL
	}
	parsed, err := uri.Parse()
	if err != nil || !validMediaServerName(parsed.Homeserver) || !id.IsValidMediaID(parsed.FileID) {
		return imp.persistMediaFailure(ctx, messageID, ref, metadata, opts)
	}
	limit := opts.MediaPolicy.MaxBytes
	if limit <= 0 {
		limit = attachmentpolicy.DefaultChatMaxBytes
	}
	downloadCtx, cancel := context.WithTimeout(ctx, attachmentpolicy.DownloadTimeout(limit))
	defer cancel()
	httpClient := *imp.runtime.Client.Client
	// The request context bounds the entire transfer, including body reads.
	httpClient.Timeout = 0
	// Media repositories may redirect to object storage. Follow HTTPS only and
	// never forward the token; a refused hop returns the 3xx as a failure.
	redirected := false
	httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" {
			return http.ErrUseLastResponse
		}
		req.Header.Del("Authorization")
		redirected = true
		return nil
	}
	_, resp, err := imp.runtime.Client.MakeFullRequestWithResp(downloadCtx, mautrix.FullRequest{
		Method: http.MethodGet, URL: imp.runtime.Client.BuildClientURL("v1", "media", "download", parsed.Homeserver, parsed.FileID),
		DontReadResponse: true, Client: &httpClient,
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		var httpErr mautrix.HTTPError
		if errors.As(err, &httpErr) && httpErr.IsStatus(http.StatusNotFound) && errors.Is(err, mautrix.MUnrecognized) {
			*imp.mediaUnavailable = true
			logging.FromContext(ctx).Warn("Matrix homeserver lacks authenticated media downloads; media stays pending for this run")
			return nil
		}
		// A redirect target never receives the token, so its 401 rejects only this file.
		if !redirected && (errors.Is(err, mautrix.MUnknownToken) || (errors.As(err, &httpErr) && httpErr.Response != nil && httpErr.Response.StatusCode == http.StatusUnauthorized)) {
			return fmt.Errorf("authenticate Matrix media download: %w", err)
		}
		if !temporaryMediaError(err) {
			return imp.persistMediaFailure(ctx, messageID, ref, metadata, opts)
		}
		return imp.persistMediaTransientFailure(ctx, messageID, ref, metadata, opts)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.ContentLength > limit {
		*imp.mediaTransientFailures = 0
		ref.State, ref.SkipReason, ref.Size = attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap, attachmentpolicy.OversizeMarkerSize(limit, resp.ContentLength)
		return mediaMutation(ctx, opts, func() error {
			return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref})
		})
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return imp.persistMediaTransientFailure(ctx, messageID, ref, metadata, opts)
	}
	*imp.mediaTransientFailures = 0
	if int64(len(data)) > limit {
		ref.State, ref.SkipReason, ref.Size = attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap, attachmentpolicy.OversizeMarkerSize(limit, int64(len(data)))
		return mediaMutation(ctx, opts, func() error {
			return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref})
		})
	}
	if content.File != nil {
		if err := content.File.DecryptInPlace(data); err != nil {
			return imp.persistMediaFailure(ctx, messageID, ref, metadata, opts)
		}
	}
	if ref.MimeType == "" {
		ref.MimeType = http.DetectContentType(data)
	}
	// A forced retry can succeed before an earlier failure's wait expires.
	metadata.Attempts, metadata.RetryAfter = 0, time.Time{}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	ref.Metadata = string(encoded)
	write := func() error {
		attachment := &msgmime.Attachment{Filename: ref.Filename, ContentType: ref.MimeType, Content: data}
		storagePath, err := export.StoreAttachmentFileIncludingEmpty(opts.AttachmentsDir, attachment)
		if err != nil {
			return fmt.Errorf("store Matrix media: %w", err)
		}
		ref.StoragePath, ref.ContentHash, ref.Size = storagePath, attachment.ContentHash, len(data)
		ref.State, ref.SkipReason = attachmentpolicy.StateStored, ""
		if err := imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref}); err != nil {
			return err
		}
		sum.AttachmentsDownloaded++
		return nil
	}
	return mediaMutation(ctx, opts, write)
}

type matrixMediaInput struct {
	URL       string  `json:"url"`
	Key       string  `json:"k,omitempty"`
	IV        string  `json:"iv,omitempty"`
	SHA256    string  `json:"sha256,omitempty"`
	Version   string  `json:"v,omitempty"`
	Algorithm *string `json:"alg,omitempty"`
}

var errUnsupportedMediaContentVersion = errors.New("unsupported Matrix media content version")

func checkMediaContentVersion(data []byte) error {
	var saved struct {
		Version int `json:"matrix_media_content_version"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.Version > 1 {
		return fmt.Errorf("%w %d", errUnsupportedMediaContentVersion, saved.Version)
	}
	return nil
}

type matrixMediaMetadata struct {
	Input      string    `json:"matrix_media_input"`
	Attempts   int       `json:"transient_attempts,omitempty"`
	RetryAfter time.Time `json:"retry_after,omitzero"`
}

func (imp *Importer) persistMediaTransientFailure(ctx context.Context, messageID int64, ref store.AttachmentRef, metadata matrixMediaMetadata, opts ImportOptions) error {
	*imp.mediaTransientFailures++
	if *imp.mediaTransientFailures >= 3 {
		*imp.mediaUnavailable = true
		logging.FromContext(ctx).Warn("Matrix media downloads stopped after three consecutive transient failures; media stays pending for this run")
	}
	metadata.Attempts++
	backoff := min(time.Hour<<min(max(metadata.Attempts-1, 0), 5), 24*time.Hour)
	metadata.RetryAfter = time.Now().Add(backoff)
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	ref.Metadata, ref.SkipReason = string(encoded), attachmentpolicy.SkipFetchFailure
	ref.State = attachmentpolicy.StatePending
	return mediaMutation(ctx, opts, func() error {
		return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref})
	})
}

func (imp *Importer) persistMediaFailure(ctx context.Context, messageID int64, ref store.AttachmentRef, metadata matrixMediaMetadata, opts ImportOptions) error {
	*imp.mediaTransientFailures = 0
	metadata.RetryAfter = time.Now().Add(7 * 24 * time.Hour)
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	ref.Metadata = string(encoded)
	ref.State, ref.SkipReason = attachmentpolicy.StateFailed, attachmentpolicy.SkipFetchFailure
	return mediaMutation(ctx, opts, func() error {
		return imp.store.ReplaceMessageMatrixAttachments(ctx, messageID, []store.AttachmentRef{ref})
	})
}
