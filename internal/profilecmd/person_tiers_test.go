package profilecmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/store"
)

// tiersStore serves a canned preview and explanation and records the arguments
// it was called with.
type tiersStore struct {
	preview     store.PersonTierPreview
	explanation *store.PersonTierExplanation
	personID    int64
	err         error
}

func (s *tiersStore) PreviewPersonTiersContext(context.Context, store.PersonTierOptions) (*store.PersonTierPreview, error) {
	return &s.preview, s.err
}

func (s *tiersStore) ExplainPersonTierContext(_ context.Context, personID int64, _ store.PersonTierOptions) (*store.PersonTierExplanation, error) {
	s.personID = personID
	return s.explanation, s.err
}

func tierRow(id int64, name string, tier int, tracked bool) store.PersonTierRow {
	rule := map[int]string{1: "tier1_intensity", 2: "tier2_two_way"}[tier]
	return store.PersonTierRow{PersonID: id, DisplayName: &name, Tier: tier, Rule: rule, Tracked: tracked}
}

func readyPreview(rows ...store.PersonTierRow) store.PersonTierPreview {
	return store.PersonTierPreview{
		AsOf: "2026-10-17", Readiness: store.PersonTierReadiness{Ready: true, Reasons: []string{}}, People: rows,
		Projection: store.PersonTierProjection{Timezone: "UTC", MaxDirect: 25},
	}
}

var tiersTestOptions = store.PersonTierOptions{
	Config: persontiers.DefaultConfig(), ActivityTimezone: "UTC", ActivityMaxDirect: 25,
}

func daemonTiersDeps(st TierStore) TierRuntime {
	return TierRuntime{
		Runtime:            testRuntime(""),
		Options:            func(context.Context) (store.PersonTierOptions, error) { return tiersTestOptions, nil },
		OpenStore:          func(context.Context) (TierStore, func(), error) { return st, func() {}, nil },
		IsDaemonSubprocess: func() bool { return true },
	}
}

func executePersonTiersCommand(t *testing.T, runtime TierRuntime, args ...string) (string, string, error) {
	t.Helper()
	command := runtime.Tiers()
	command.SetArgs(args)
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	err := command.ExecuteContext(t.Context())
	return stdout.String(), stderr.String(), err
}

func TestPersonTiersPreviewPrintsATable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	last := "2026-10-16"
	row := tierRow(3, "Cleo", 1, false)
	row.LastContactDate = &last
	st := &tiersStore{preview: readyPreview(row)}
	st.preview.Projection = store.PersonTierProjection{Timezone: "America/New_York", MaxDirect: 25}
	stdout, _, err := executePersonTiersCommand(t, daemonTiersDeps(st), "preview")
	require.NoError(err)
	assert.Contains(stdout, "counts built with timezone America/New_York, direct limit 25")
	assert.Regexp(`1\s+3\s+Cleo\s+tier1_intensity\s+false\s+2026-10-16`, stdout)
}

func TestPersonTiersWarnOnceWhenReadinessIsNotReady(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := &tiersStore{preview: readyPreview(tierRow(3, "Cleo", 1, false))}
	st.preview.Readiness = store.PersonTierReadiness{Reasons: []string{"watermark_behind", "settings_changed: stored timezone UTC and direct limit 25, configured UTC and 1"}}
	stdout, stderr, err := executePersonTiersCommand(t, daemonTiersDeps(st), "preview", "--json")
	require.NoError(err)
	assert.Equal(1, strings.Count(stderr, "Warning:"))
	assert.Contains(stderr, "watermark_behind")
	assert.Contains(stderr, "settings_changed")
	assert.True(json.Valid([]byte(stdout)), "stdout stays JSON")
}

func TestPersonTiersExplain(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	name := "Seven"
	last := "2026-10-16"
	st := &tiersStore{explanation: &store.PersonTierExplanation{
		PersonID: 7, DisplayName: &name, Tier: 2, Rule: "tier2_two_way", Tracked: true, AsOf: "2026-10-17",
		LastContactDate: &last,
		Projection:      store.PersonTierProjection{Timezone: "UTC", MaxDirect: 25},
		Signals: persontiers.Signals{
			OutboundLong: 2, InboundLong: 2, ActiveDaysLong: 4,
			ExcludedListEvents: 4, LargeAudienceInboundEvents: 9,
		},
		Thresholds: []persontiers.ThresholdCheck{
			{Name: "tier2.min_active_days_long", Observed: 4, Required: 3, Enabled: true, Met: true},
			{Name: "tier2.min_meeting_days_long", Observed: 0, Required: 0},
		},
	}}
	stdout, _, err := executePersonTiersCommand(t, daemonTiersDeps(st), "explain", "7")
	require.NoError(err)
	assert.Equal(int64(7), st.personID)
	assert.Contains(stdout, "Tier: 2")
	assert.Contains(stdout, "Last counted: 2026-10-16")
	assert.Contains(stdout, "Projection: timezone UTC, direct limit 25")
	assert.Contains(stdout, "Excluded list messages: 4")
	assert.Contains(stdout, "Large-audience inbound messages: 9")
	assert.Regexp(`tier2.min_active_days_long\s+4\s+3\s+true`, stdout)
	assert.Regexp(`tier2.min_meeting_days_long\s+0\s+off\s+false`, stdout)
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestPersonTiersRenderTextAndJSONAndReportFailures(t *testing.T) {
	name := "Seven"
	st := &tiersStore{
		preview: readyPreview(tierRow(7, name, 2, true)),
		explanation: &store.PersonTierExplanation{
			PersonID: 7, DisplayName: &name, Tier: 2, Rule: "tier2_two_way", AsOf: "2026-10-17",
			Readiness: store.PersonTierReadiness{Ready: true, Reasons: []string{}},
		},
	}
	for _, args := range [][]string{{"preview"}, {"explain", "7"}} {
		t.Run(args[0], func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			withJSON := append(append([]string{}, args...), "--json")
			text, _, err := executePersonTiersCommand(t, daemonTiersDeps(st), args...)
			require.NoError(err)
			assert.Contains(text, "tier2_two_way")
			assert.False(json.Valid([]byte(text)))
			encoded, _, err := executePersonTiersCommand(t, daemonTiersDeps(st), withJSON...)
			require.NoError(err)
			assert.True(json.Valid([]byte(encoded)))
			assert.Contains(encoded, "{\n  \"")
			assert.Contains(encoded, `"rule": "tier2_two_way"`)

			failed := &tiersStore{err: errors.New("synthetic operation failure")}
			for _, line := range [][]string{args, withJSON} {
				command := daemonTiersDeps(st).Tiers()
				command.SetArgs(line)
				writeErr := errors.New("synthetic write failure")
				command.SetOut(failingWriter{writeErr})
				command.SetErr(io.Discard)
				require.ErrorIs(command.ExecuteContext(t.Context()), writeErr)

				command = daemonTiersDeps(failed).Tiers()
				command.SetArgs(line)
				command.SilenceUsage = true
				var stdout bytes.Buffer
				command.SetOut(&stdout)
				command.SetErr(io.Discard)
				require.ErrorIs(command.ExecuteContext(t.Context()), failed.err)
				assert.Empty(stdout.String())
			}
		})
	}
}
