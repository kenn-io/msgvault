package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type purgeMediaFixture struct {
	store       *store.Store
	config      *config.Config
	excludedID  int64
	retainedID  int64
	contentHash string
	contentPath string
	fullPath    string
}

func newPurgeMediaFixture(t *testing.T, provider string) purgeMediaFixture {
	t.Helper()
	st := testutil.NewTestStore(t)
	dataDir := t.TempDir()
	cfg := &config.Config{
		Data:   config.DataConfig{DataDir: dataDir},
		Beeper: config.BeeperConfig{MediaScope: string(attachmentpolicy.ScopeDirect)},
		Inline: config.InlineConfig{MediaScope: string(attachmentpolicy.ScopeDirect)},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	newMessage := func(sourceMessageID, conversationType string, participants int) int64 {
		identifier, messageType := "signal", provider
		switch provider {
		case chatwoot.SourceType:
			accountID := int64(9)
			if sourceMessageID == "retained" {
				accountID, messageType = 10, "meeting_transcript"
			}
			identifier = chatwoot.SourceIdentifier("https://chatwoot.example.com", accountID, 8)
		case sourceTypeInline:
			identifier = "api.inline.chat:user:42"
		}
		source, err := st.GetOrCreateSource(provider, identifier)
		require.NoError(t, err)
		conversationID, err := st.EnsureConversationWithType(
			source.ID, "conversation-"+sourceMessageID, conversationType, sourceMessageID,
		)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET participant_count = ? WHERE id = ?`), participants, conversationID)
		require.NoError(t, err)
		messageID, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conversationID,
			SourceMessageID: sourceMessageID, MessageType: messageType,
		})
		require.NoError(t, err)
		return messageID
	}
	excludedMessageID := newMessage("excluded", "channel", 20)
	retainedMessageID := newMessage("retained", "direct_chat", 2)
	hash := strings.Repeat("ab", 32)
	path := hash[:2] + "/" + hash
	replaceAttachments := st.ReplaceMessageBeeperAttachments
	switch provider {
	case chatwoot.SourceType:
		replaceAttachments = st.ReplaceMessageChatwootAttachments
	case sourceTypeInline:
		replaceAttachments = st.ReplaceMessageInlineProviderAttachments
	}
	for messageID, sourceAttachmentID := range map[int64]string{
		excludedMessageID: provider + ":excluded",
		retainedMessageID: provider + ":retained",
	} {
		require.NoError(t, replaceAttachments(messageID, []store.AttachmentRef{{
			SourceAttachmentID: sourceAttachmentID,
			StoragePath:        path,
			ContentHash:        hash,
			Size:               100,
			State:              attachmentpolicy.StateStored,
		}}))
	}
	fullPath := filepath.Join(cfg.AttachmentsDir(), filepath.FromSlash(path))
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte("shared attachment"), 0o600))

	attachmentID := func(messageID int64) int64 {
		var id int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM attachments WHERE message_id = ?`), messageID).Scan(&id))
		return id
	}
	return purgeMediaFixture{
		store: st, config: cfg,
		excludedID: attachmentID(excludedMessageID), retainedID: attachmentID(retainedMessageID),
		contentHash: hash, contentPath: path, fullPath: fullPath,
	}
}

func (f purgeMediaFixture) deps() purgeExcludedMediaDeps {
	return purgeExcludedMediaDeps{
		openStore:  func() (*store.Store, func(), error) { return f.store, func() {}, nil },
		config:     func() *config.Config { return f.config },
		removeFile: os.Remove,
	}
}

func (f purgeMediaFixture) state(t *testing.T, attachmentID int64) attachmentpolicy.DownloadState {
	t.Helper()
	var state sql.NullString
	require.NoError(t, f.store.DB().QueryRowContext(
		t.Context(),
		f.store.Rebind(`SELECT attachment_state FROM attachments WHERE id = ?`), attachmentID,
	).Scan(&state))
	return attachmentpolicy.DownloadState(state.String)
}

func TestPurgeExcludedMediaDryRunAndApplyPreservesSharedBlob(t *testing.T) {
	for _, sourceType := range []string{sourceTypeBeeper, sourceTypeInline} {
		t.Run(sourceType, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := newPurgeMediaFixture(t, sourceType)

			dryRun := newPurgeExcludedMediaLocalCmd(f.deps())
			var dryOutput bytes.Buffer
			dryRun.SetOut(&dryOutput)
			dryRun.SetErr(&dryOutput)
			dryRun.SetArgs([]string{"--dry-run"})
			require.NoError(dryRun.Execute())
			assert.Contains(dryOutput.String(), "Would exclude 1 stored attachment occurrence(s)")
			assert.Equal(attachmentpolicy.StateStored, f.state(t, f.excludedID))
			assert.Equal(attachmentpolicy.StateStored, f.state(t, f.retainedID))
			assert.FileExists(f.fullPath)

			apply := newPurgeExcludedMediaLocalCmd(f.deps())
			var applyOutput bytes.Buffer
			apply.SetOut(&applyOutput)
			apply.SetErr(&applyOutput)
			apply.SetArgs([]string{"--yes"})
			require.NoError(apply.Execute())
			assert.Contains(applyOutput.String(), "Excluded 1 stored attachment occurrence(s)")
			assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
			assert.Equal(attachmentpolicy.StateStored, f.state(t, f.retainedID))
			assert.FileExists(f.fullPath, "shared blob must remain while one stored occurrence references it")

			f.config.Beeper.MediaScope = string(attachmentpolicy.ScopeNone)
			f.config.Inline.MediaScope = string(attachmentpolicy.ScopeNone)
			removeLast := newPurgeExcludedMediaLocalCmd(f.deps())
			removeLast.SetOut(&bytes.Buffer{})
			removeLast.SetErr(&bytes.Buffer{})
			removeLast.SetArgs([]string{"--yes"})
			require.NoError(removeLast.Execute())
			assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.retainedID))
			assert.NoFileExists(f.fullPath)
		})
	}
}

func TestMediaPolicyForSlackdumpUsesSlackWorkspaceConfig(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	current := &config.Config{Slack: config.SlackConfig{
		MaxMediaMB: 7,
		AccountsConfig: map[string]config.MediaAccountConfig{
			"T_TEST": {MaxMediaMB: 11},
		},
	}}

	policy, ok := mediaPolicyForAttachment(current, store.AttachmentPolicyCandidate{SourceType: "slackdump", SourceIdentifier: "T_TEST:UALICE"})
	require.True(ok)
	assert.Equal(int64(11)<<20, policy.MaxBytes)

	current.Twilio = []config.TwilioSource{{Identifier: "work", MaxMediaMB: 1}}
	policy, ok = mediaPolicyForAttachment(current, store.AttachmentPolicyCandidate{SourceType: "twilio", SourceIdentifier: "work"})
	require.True(ok)
	assert.Equal(int64(1)<<20, policy.MaxBytes)

	current.Bland = []config.BlandSource{{Identifier: "work", MaxMediaMB: 2}}
	policy, ok = mediaPolicyForAttachment(current, store.AttachmentPolicyCandidate{SourceType: "bland", SourceIdentifier: "work"})
	require.True(ok)
	assert.Equal(int64(2)<<20, policy.MaxBytes)
}

func TestMediaPolicyForMatrixUsesAccountConfig(t *testing.T) {
	current := &config.Config{Matrix: config.MatrixConfig{MaxMediaMB: 7, AccountsConfig: map[string]config.MediaAccountConfig{"@archive:example.org": {MaxMediaMB: 3}}}}

	policy, ok := mediaPolicyForAttachment(current, store.AttachmentPolicyCandidate{SourceType: sourceTypeMatrix, SourceIdentifier: "@archive:example.org"})
	require.True(t, ok)
	assert.Equal(t, int64(3)<<20, policy.MaxBytes)
}

func TestPurgeExcludedMatrixMediaAfterAllToDirectScopeChange(t *testing.T) {
	req, check := require.New(t), assert.New(t)
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	f.config.Matrix.MediaScope = string(attachmentpolicy.ScopeAll)
	_, err := f.store.DB().ExecContext(t.Context(), `UPDATE sources SET source_type = 'matrix', identifier = '@archive:example.org'`)
	req.NoError(err)
	_, err = f.store.DB().ExecContext(t.Context(), `UPDATE conversations SET conversation_type = 'group_chat' WHERE conversation_type = 'channel'`)
	req.NoError(err)
	_, err = f.store.DB().ExecContext(t.Context(), `UPDATE attachments SET source_attachment_id = REPLACE(source_attachment_id, 'beeper:', 'matrix:')`)
	req.NoError(err)
	run := func() {
		command := newPurgeExcludedMediaLocalCmd(f.deps())
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"--yes"})
		req.NoError(command.Execute())
	}
	run()
	check.Equal(attachmentpolicy.StateStored, f.state(t, f.excludedID))
	check.Equal(attachmentpolicy.StateStored, f.state(t, f.retainedID))
	f.config.Matrix.MediaScope = string(attachmentpolicy.ScopeDirect)
	run()
	check.Equal(attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
	check.Equal(attachmentpolicy.StateStored, f.state(t, f.retainedID))
	check.FileExists(f.fullPath)
	var reason string
	req.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT attachment_skip_reason FROM attachments WHERE id = ?`), f.excludedID).Scan(&reason))
	check.Equal(string(attachmentpolicy.SkipPolicyScope), reason)
}

func TestPurgeExcludedWhatsAppBridgeMedia(t *testing.T) {
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	f.config.Matrix.Media = new(false)
	_, err := f.store.DB().ExecContext(t.Context(), `UPDATE sources SET source_type = 'whatsapp', identifier = '+33600000001'`)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE attachments SET source_attachment_id = 'matrix:mxc://example.org/photo' WHERE id = ?`), f.excludedID)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(t.Context(), `UPDATE messages SET size_estimate = 100`)
	require.NoError(t, err)
	_, err = f.store.GetOrCreateSource(sourceTypeMatrix, "@archive:example.org")
	require.NoError(t, err)
	f.config.Matrix.AccountsConfig = map[string]config.MediaAccountConfig{"@archive:example.org": {Media: new(true)}}
	run := func() {
		command := newPurgeExcludedMediaLocalCmd(f.deps())
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"--yes"})
		require.NoError(t, command.Execute())
	}
	run()
	assert.Equal(t, attachmentpolicy.StateStored, f.state(t, f.excludedID), "an account override admits the file")
	f.config.Matrix.AccountsConfig = nil
	run()
	assert.Equal(t, attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
	assert.Equal(t, attachmentpolicy.StateStored, f.state(t, f.retainedID))
	assert.FileExists(t, f.fullPath)
	var size int64
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT m.size_estimate FROM messages m JOIN attachments a ON a.message_id = m.id WHERE a.id = ?`), f.excludedID).Scan(&size))
	assert.Zero(t, size, "purged bridged media no longer counts toward the message size")
}

func TestPurgeExcludedMediaPreservesBlobReferencedByThumbnail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`
		UPDATE attachments
		SET content_hash = NULL, attachment_state = NULL, storage_path = ?, thumbnail_hash = ?, thumbnail_path = ?
		WHERE id = ?
		RETURNING id
	`), "thumbnail-only", f.contentHash, f.contentPath, f.retainedID).Scan(&f.retainedID))

	command := newPurgeExcludedMediaLocalCmd(f.deps())
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--yes"})
	require.NoError(command.Execute())

	assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
	assert.FileExists(f.fullPath, "thumbnail references keep the shared loose blob live")
}

func TestPurgeExcludedMediaRefusalLeavesArchiveUnchanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	command := newPurgeExcludedMediaLocalCmd(f.deps())
	var output bytes.Buffer
	command.SetIn(strings.NewReader("n\n"))
	command.SetOut(&output)
	command.SetErr(&output)
	require.NoError(command.Execute())

	assert.Contains(output.String(), "Aborted.")
	assert.Equal(attachmentpolicy.StateStored, f.state(t, f.excludedID))
	assert.FileExists(f.fullPath)
}

func TestPurgeExcludedMediaRetriesAndContinuesLooseBlobCleanup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	f.config.Beeper.MediaScope = string(attachmentpolicy.ScopeNone)
	orphanHash := strings.Repeat("cd", 32)
	orphanPath := orphanHash[:2] + "/" + orphanHash
	orphanFullPath := filepath.Join(f.config.AttachmentsDir(), filepath.FromSlash(orphanPath))
	require.NoError(os.MkdirAll(filepath.Dir(orphanFullPath), 0o755))
	require.NoError(os.WriteFile(orphanFullPath, []byte("unreferenced attachment"), 0o600))

	deps := f.deps()
	deps.removeFile = func(path string) error {
		if path == f.fullPath {
			return errors.New("synthetic removal failure")
		}
		return os.Remove(path)
	}
	first := newPurgeExcludedMediaLocalCmd(deps)
	first.SetOut(&bytes.Buffer{})
	first.SetErr(&bytes.Buffer{})
	first.SetArgs([]string{"--yes"})
	require.Error(first.Execute())
	assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
	assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.retainedID))
	assert.FileExists(f.fullPath)
	assert.NoFileExists(orphanFullPath, "cleanup continues after an individual removal failure")

	retry := newPurgeExcludedMediaLocalCmd(f.deps())
	retry.SetOut(&bytes.Buffer{})
	retry.SetErr(&bytes.Buffer{})
	retry.SetArgs([]string{"--yes"})
	require.NoError(retry.Execute())
	assert.NoFileExists(f.fullPath, "a later run sweeps dead blobs even with no new exclusions")
}

func TestSweepAttachmentCandidates(t *testing.T) {
	assert := assert.New(t)
	f := newPurgeMediaFixture(t, sourceTypeBeeper)
	dir := f.config.AttachmentsDir()
	removed := seedAttachmentFile(t, dir, "aa/orphan", "orphan")
	failed := seedAttachmentFile(t, dir, "aa/failed", "failed")
	outside := seedAttachmentFile(t, filepath.Dir(dir), "outside", "outside")
	counts, err := sweepAttachmentCandidates(t.Context(), f.store, dir, []attachmentFileCandidate{
		{path: f.contentPath},
		{path: "../outside"},
		{path: "aa/failed"},
		{path: "aa/missing"},
		{path: "aa/orphan"},
	}, func(path string) error {
		if path == failed {
			return errors.New("synthetic removal failure")
		}
		return os.Remove(path)
	})
	require.Error(t, err)
	assert.Equal(attachmentSweepCounts{removed: 1, missing: 1, preserved: 1}, counts)
	assert.FileExists(f.fullPath, "path-only references preserve content")
	assert.FileExists(outside, "paths outside the attachment directory survive")
	assert.NoFileExists(removed, "cleanup continues after a failed unlink")
}

func TestSweepUnreferencedLooseMedia(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		assert := assert.New(t)
		f := newPurgeMediaFixture(t, sourceTypeBeeper)
		dir := f.config.AttachmentsDir()
		paths := make([]string, 0, 3)
		for _, hash := range []string{strings.Repeat("cd", 32), "cd" + strings.Repeat("ef", 31), strings.Repeat("ef", 32)} {
			paths = append(paths, seedAttachmentFile(t, dir, hash[:2]+"/"+hash, "orphan"))
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		removed, err := sweepUnreferencedLooseMedia(ctx, f.store, dir, func(path string) error {
			err := os.Remove(path)
			if err == nil {
				cancel()
			}
			return err
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(1, removed)
		assert.NoFileExists(paths[0])
		assert.FileExists(paths[2])
		assert.Equal(1, strings.Count(err.Error(), context.Canceled.Error()), "report cancellation once")
	})
	t.Run("missing files", func(t *testing.T) {
		f := newPurgeMediaFixture(t, sourceTypeBeeper)
		hash := strings.Repeat("cd", 32)
		seedAttachmentFile(t, f.config.AttachmentsDir(), hash[:2]+"/"+hash, "orphan")
		removed, err := sweepUnreferencedLooseMedia(t.Context(), f.store, f.config.AttachmentsDir(), func(path string) error {
			require.NoError(t, os.Remove(path))
			return os.ErrNotExist // Another cleanup removed the file before this unlink.
		})
		require.NoError(t, err)
		assert.Zero(t, removed)
	})
}

// TestPurgeExcludedMediaRetainsUnresolvedRostersUnderParticipantLimit keeps
// the purge from deleting media on the strength of a roster nobody has
// archived — one a sync could not read, or one recorded before rosters were —
// because the accumulated participant rows may exceed the limit even when the
// current membership does not. Only the scope, account, and size rules apply
// until a sync records the roster, and the dry run says what was left in place.
func TestPurgeExcludedMediaRetainsUnresolvedRostersUnderParticipantLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	cfg := &config.Config{
		Data:  config.DataConfig{DataDir: t.TempDir()},
		Teams: config.TeamsConfig{MediaMaxParticipants: 4, MaxMediaMB: 1},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	source, err := st.GetOrCreateSource(sourceTypeTeams, "me@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "team/channel", "channel", "Releases")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET participant_count = ? WHERE id = ?`), 20, conversationID)
	require.NoError(err)
	require.NoError(st.MarkConversationMemberCountUnknown(conversationID))
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "m1", MessageType: sourceTypeTeams,
	})
	require.NoError(err)
	smallHash := strings.Repeat("ab", 32)
	largeHash := strings.Repeat("cd", 32)
	require.NoError(st.ReplaceMessageInlineAttachments(t.Context(), messageID, []store.AttachmentRef{
		{
			SourceAttachmentID: "teams:inline:small", StoragePath: smallHash[:2] + "/" + smallHash,
			ContentHash: smallHash, Size: 100, State: attachmentpolicy.StateStored,
		},
		{
			SourceAttachmentID: "teams:inline:large", StoragePath: largeHash[:2] + "/" + largeHash,
			ContentHash: largeHash, Size: 2 << 20, State: attachmentpolicy.StateStored,
		},
	}, false))
	// A conversation archived before rosters were recorded: many accumulated
	// participants, no membership record at all.
	legacyID, err := st.EnsureConversationWithType(source.ID, "team/legacy", "channel", "Legacy")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET participant_count = ? WHERE id = ?`), 20, legacyID)
	require.NoError(err)
	legacyMessageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: legacyID,
		SourceMessageID: "m2", MessageType: sourceTypeTeams,
	})
	require.NoError(err)
	legacyHash := strings.Repeat("ef", 32)
	require.NoError(st.ReplaceMessageInlineAttachments(t.Context(), legacyMessageID, []store.AttachmentRef{{
		SourceAttachmentID: "teams:inline:legacy", StoragePath: legacyHash[:2] + "/" + legacyHash,
		ContentHash: legacyHash, Size: 100, State: attachmentpolicy.StateStored,
	}}, false))
	deps := purgeExcludedMediaDeps{
		openStore:  func() (*store.Store, func(), error) { return st, func() {}, nil },
		config:     func() *config.Config { return cfg },
		removeFile: os.Remove,
	}
	dryRun := func() string {
		cmd := newPurgeExcludedMediaLocalCmd(deps)
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs([]string{"--dry-run"})
		require.NoError(cmd.Execute())
		return output.String()
	}

	output := dryRun()
	assert.Contains(output, "Would exclude 1 stored attachment occurrence(s)")
	assert.Contains(output, "size_cap: 1")
	assert.NotContains(output, string(attachmentpolicy.SkipParticipantThreshold))
	assert.Contains(output, "2 stored attachment occurrence(s) left in place: conversation membership is not archived",
		"the dry run must say what the participant limit could not evaluate")

	cfg.Teams.MediaScope = string(attachmentpolicy.ScopeDirect)
	output = dryRun()
	assert.Contains(output, "Would exclude 3 stored attachment occurrence(s)")
	assert.Contains(output, "policy_scope: 3")
	assert.NotContains(output, "left in place")
	cfg.Teams.MediaScope = ""

	// Rosters the sync has read make the participant limit authoritative.
	require.NoError(st.SetConversationMemberCount(conversationID, 20))
	require.NoError(st.SetConversationMemberCount(legacyID, 20))
	output = dryRun()
	assert.Contains(output, "Would exclude 3 stored attachment occurrence(s)")
	assert.Contains(output, "participant_threshold: 3")
	assert.NotContains(output, "left in place")
}

func TestPurgeExcludedMediaAppliesIMessageParticipantLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members int
		limit   int
		purged  bool
	}{
		{"over the limit", 21, config.DefaultMediaMaxParticipants, true},
		{"at the limit", 20, config.DefaultMediaMaxParticipants, false},
		{"within a raised configured limit", 21, 30, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			cfg := &config.Config{
				Data:     config.DataConfig{DataDir: t.TempDir()},
				IMessage: config.IMessageConfig{MediaMaxParticipants: tc.limit},
			}
			source, err := st.GetOrCreateSource(sourceTypeAppleMessages, "local")
			require.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, "any;+;group", "group_chat", "Group")
			require.NoError(err)
			require.NoError(st.SetConversationMemberCount(conversationID, tc.members))
			messageID, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: conversationID,
				SourceMessageID: "1", MessageType: "imessage",
			})
			require.NoError(err)
			hash := strings.Repeat("ab", 32)
			path := hash[:2] + "/" + hash
			require.NoError(st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
				SourceAttachmentID: "imessage:1", SourcePartKey: "imessage:1",
				StoragePath: path, ContentHash: hash, Size: 100,
				Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
				State: attachmentpolicy.StateStored,
			}))
			fullPath := filepath.Join(cfg.AttachmentsDir(), filepath.FromSlash(path))
			require.NoError(os.MkdirAll(filepath.Dir(fullPath), 0o755))
			require.NoError(os.WriteFile(fullPath, []byte("attachment"), 0o600))
			deps := purgeExcludedMediaDeps{
				openStore:  func() (*store.Store, func(), error) { return st, func() {}, nil },
				config:     func() *config.Config { return cfg },
				removeFile: os.Remove,
			}
			run := func(arg string) string {
				cmd := newPurgeExcludedMediaLocalCmd(deps)
				var output bytes.Buffer
				cmd.SetOut(&output)
				cmd.SetErr(&output)
				cmd.SetArgs([]string{arg})
				require.NoError(cmd.Execute())
				return output.String()
			}

			dryRun := run("--dry-run")
			run("--yes")
			var state, reason sql.NullString
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT attachment_state, attachment_skip_reason FROM attachments WHERE message_id = ?`), messageID,
			).Scan(&state, &reason))
			if tc.purged {
				assert.Contains(dryRun, "Would exclude 1 stored attachment occurrence(s)")
				assert.Contains(dryRun, "participant_threshold: 1")
				assert.Equal(string(attachmentpolicy.StateSkipped), state.String)
				assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason.String)
				assert.NoFileExists(fullPath)
				return
			}
			assert.Contains(dryRun, "Would exclude 0 stored attachment occurrence(s)")
			assert.NotContains(dryRun, "left in place", "an archived roster is resolved")
			assert.Equal(string(attachmentpolicy.StateStored), state.String)
			assert.FileExists(fullPath)
		})
	}
}

func TestChatwootPurgeResolvesAccountPolicyAndSharedMeetings(t *testing.T) {
	for _, state := range []attachmentpolicy.DownloadState{attachmentpolicy.StateStored, attachmentpolicy.StateFailed, attachmentpolicy.StatePending, attachmentpolicy.StateSkipped} {
		t.Run(string(state), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newPurgeMediaFixture(t, chatwoot.SourceType)
			disabled := false
			f.config.Chatwoot = []config.ChatwootSource{
				{Identifier: "renamed", URL: "https://chatwoot.example.com/", AccountID: 9, Media: &disabled},
				{Identifier: "other", URL: "https://chatwoot.example.com", AccountID: 10},
			}
			for _, invalid := range []string{"https://chatwoot.example.com/accounts/9/inboxes/08", "https://chatwoot.example.com/accounts/99/inboxes/8"} {
				_, ok := mediaPolicyForAttachment(f.config, store.AttachmentPolicyCandidate{SourceType: chatwoot.SourceType, SourceIdentifier: invalid})
				assert.False(ok)
			}
			run := func() {
				command := newPurgeExcludedMediaLocalCmd(f.deps())
				command.SetOut(&bytes.Buffer{})
				command.SetErr(&bytes.Buffer{})
				command.SetArgs([]string{"--yes"})
				require.NoError(command.Execute())
			}
			_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE attachments SET attachment_state = ? WHERE id IN (?, ?)`), state, f.excludedID, f.retainedID)
			require.NoError(err)
			dryRun := newPurgeExcludedMediaLocalCmd(f.deps())
			dryRun.SetOut(&bytes.Buffer{})
			dryRun.SetErr(&bytes.Buffer{})
			dryRun.SetArgs([]string{"--dry-run"})
			require.NoError(dryRun.Execute())
			assert.Equal(state, f.state(t, f.excludedID))
			assert.FileExists(f.fullPath)
			run()
			assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.excludedID))
			assert.Equal(state, f.state(t, f.retainedID))
			assert.FileExists(f.fullPath)
			f.config.Chatwoot[1].Media = &disabled
			run()
			assert.Equal(attachmentpolicy.StateSkipped, f.state(t, f.retainedID))
			assert.NoFileExists(f.fullPath)
		})
	}
}
