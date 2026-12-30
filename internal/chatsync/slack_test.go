package chatsync

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolveSlackSyncSourcesFiltersByTeam(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	_, err := Runner{Store: st}.slackSources(t.Context(), "")
	require.ErrorContains(err, "no Slack workspaces registered")

	_, err = st.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeSlack, "T02:UOTHER")
	require.NoError(err)

	all, err := Runner{Store: st}.slackSources(t.Context(), "")
	require.NoError(err)
	assert.Len(all, 2)

	one, err := Runner{Store: st}.slackSources(t.Context(), "T02")
	require.NoError(err)
	require.Len(one, 1)
	assert.Equal("T02:UOTHER", one[0].Identifier)

	_, err = Runner{Store: st}.slackSources(t.Context(), "TYPO")
	require.ErrorContains(err, `slack workspace "TYPO" is not registered`)
}

func TestResolveSlackSyncSourcesSkipsRetiredWorkspaces(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	retired, err := st.GetOrCreateSource(sourceTypeSlack, "T01:UOLD")
	require.NoError(err)
	active, err := st.GetOrCreateSource(sourceTypeSlack, "T02:UNEW")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)

	all, err := Runner{Store: st}.slackSources(t.Context(), "")
	require.NoError(err)
	require.Len(all, 1)
	assert.Equal(active.ID, all[0].ID)

	_, err = Runner{Store: st}.slackSources(t.Context(), "T01")
	require.ErrorIs(err, store.ErrSourceRetired)
}

func TestScheduledSlackAttemptsResumeAfterInterruptedWorkspace(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	for _, identifier := range []string{"T01:U01", "T02:U02", "T03:U03"} {
		_, err := st.GetOrCreateSource(sourceTypeSlack, identifier)
		require.NoError(err)
	}
	sources, err := Runner{Store: st}.slackSources(t.Context(), "")
	require.NoError(err)
	rotation := &SlackRotation{}
	ctx, cancel := context.WithCancel(t.Context())
	var first []string
	runner := Runner{RecordAttempt: func(_ context.Context, _, _ string, err error) error { return err }}
	err = runner.runScheduledSlackAttempts(ctx, sources, rotation, func(src *store.Source) (bool, error) {
		first = append(first, src.Identifier)
		cancel() // the scheduler's hard yield interrupted this workspace
		return true, context.Canceled
	}, func() error { return nil })
	require.ErrorIs(err, context.Canceled)
	assert.Equal([]string{sources[0].Identifier}, first)

	var resumed []string
	err = runner.runScheduledSlackAttempts(t.Context(), sources, rotation,
		func(src *store.Source) (bool, error) {
			resumed = append(resumed, src.Identifier)
			return true, nil
		}, func() error { return nil })
	require.NoError(err)
	assert.Equal(append(append([]string{}, sources[1].Identifier, sources[2].Identifier), sources[0].Identifier), resumed,
		"the next scheduler run resumes after the interrupted workspace")
}

func TestWriteSlackProgressSanitizesProviderNames(t *testing.T) {
	var out bytes.Buffer
	Runner{Out: &out}.progress(
		"conversation 1/1 (Testers\x1b]52;c;Y2xpcA==\x07\x1b[31mRed\x1b[0m\nNext): 3 messages")

	assert.Equal(t, "  conversation 1/1 (TestersRed Next): 3 messages\n", out.String())
	assert.NotContains(t, out.String(), "\x1b")
}

func TestSlackImportOptionsApplyConfigThenRequestChoices(t *testing.T) {
	assert := assert.New(t)
	runner := Runner{Config: &config.Config{
		HomeDir: t.TempDir(),
		Slack: config.SlackConfig{
			PrivateChannels: new(false),
			Channels:        []string{"eng"},
			ExcludeChannels: []string{"noise"},
			DMs:             new(false),
			GroupDMs:        new(true),
			Media:           new(false),
			MaxMediaMB:      7,
		},
	}}

	opts := runner.slackImportOptions("T01", "UME", SlackOptions{})
	assert.Equal("T01", opts.TeamID)
	assert.Equal("UME", opts.UserID)
	assert.False(opts.NoMedia, "persistent config is represented by typed policy, not the one-run flag")
	assert.Equal(attachmentpolicy.SkipPolicyScope, opts.MediaPolicy.DisabledReason)
	assert.Equal(int64(7)<<20, opts.MaxMediaBytes)
	assert.Equal([]string{"eng"}, opts.IncludeChannels)
	assert.Equal([]string{"noise"}, opts.ExcludeChannels)
	assert.True(opts.ExcludeDMs)
	assert.True(opts.ExcludePrivateChannels)
	assert.False(opts.ExcludeGroupDMs)

	opts = runner.slackImportOptions("T01", "UME", SlackOptions{PrivateChannels: new(true), DMs: new(true), GroupDMs: new(false)})
	assert.False(opts.ExcludePrivateChannels)
	assert.False(opts.ExcludeDMs)
	assert.True(opts.ExcludeGroupDMs)
}

func TestSlackBackfillReportsWorkspaceAndCacheErrors(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(t, err)
	home := t.TempDir()
	cacheErr := errors.New("cache refresh failed")
	runner := Runner{
		Store: st, Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}},
		Out: &bytes.Buffer{}, RefreshCache: func(context.Context) error { return cacheErr },
	}

	err = runner.BackfillSlackMedia(t.Context(), "")
	require.ErrorContains(t, err, "1 workspace(s) failed: T01: no Slack token")
	require.ErrorIs(t, err, cacheErr)
}

func TestSlackSummariesReportSkipsAndErrors(t *testing.T) {
	for name, write := range map[string]func(Runner, *slack.ImportSummary){
		"sync":     func(r Runner, sum *slack.ImportSummary) { r.writeSlackSummary("workspace", sum) },
		"backfill": func(r Runner, sum *slack.ImportSummary) { r.writeSlackBackfillSummary("workspace", sum) },
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			var out bytes.Buffer
			write(Runner{Out: &out}, &slack.ImportSummary{
				AttachmentsSkipped: 2, Errors: 2, FirstMediaError: "F123: \x1b[31mslack file GET: status 503\x1b[0m\n",
			})
			assert.Contains(out.String(), "skipped by policy, 2 errors, first media error: F123: slack file GET: status 503 \n")
			out.Reset()
			write(Runner{Out: &out}, &slack.ImportSummary{})
			assert.NotContains(out.String(), "errors")
			assert.NotContains(out.String(), "first media error")
		})
	}
}
