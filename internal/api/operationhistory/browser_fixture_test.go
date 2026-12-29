package operationhistory

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/operations"
)

func TestBrowserOperationFixtureUsesProductionPublicProjection(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "web", "tests", "e2e", "fixtures", "operations-public.json"))
	requirements.NoError(err)
	var fixture struct {
		OperationRunsResponse

		JobRuns []OperationRunSummary `json:"job_runs"`
	}
	requirements.NoError(json.Unmarshal(raw, &fixture))
	requirements.Len(fixture.Runs, 4)
	requirements.Len(fixture.JobRuns, 6)
	runs := slices.Concat(fixture.Runs, fixture.JobRuns)

	archive := apitest.OperationKeyring{}
	codec := Codec{
		keyring: archive,
		random:  bytes.NewReader(bytes.Repeat([]byte{0x24}, operationTokenNonceBytes*len(runs))),
	}
	for index, browserRun := range runs {
		t.Run(string(browserRun.Kind), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			run := browserFixtureRun(t, index, browserRun)
			require.NoError(run.Validate())

			projected, err := RunSummary(t.Context(), codec, run, apitest.OperationArchiveUID)
			require.NoError(err)
			assert.Equal(browserRun, projected)

			decoded, err := codec.DecodeRunReference(t.Context(), browserRun.ID, apitest.OperationArchiveUID)
			require.NoError(err)
			assert.Equal(run.ID, decoded)
		})
	}
}

func browserFixtureRun(t *testing.T, index int, summary OperationRunSummary) operations.Run {
	t.Helper()

	var (
		id  operations.StableID
		err error
	)
	if summary.Kind == operations.KindPersonSweep {
		id, err = operations.NewTextID(summary.Kind, "browser-person-sweep")
	} else {
		id, err = operations.NewInt64ID(summary.Kind, int64(index+101))
	}
	require.NoError(t, err)

	run := operations.Run{
		ID: id, Lane: summary.Lane, State: summary.State, Trigger: summary.Trigger,
		StartedAt: summary.StartedAt, FinishedAt: summary.FinishedAt,
		Counters: make([]operations.PublicCounter, 0, len(summary.Counters)),
	}
	for _, counter := range summary.Counters {
		run.Counters = append(run.Counters, operations.PublicCounter{
			Name: counter.Name, Unit: counter.Unit, Value: counter.Value,
		})
	}
	if summary.Error != nil {
		run.Error = &operations.PublicError{Code: summary.Error.Code, Message: summary.Error.Message}
	}
	return run
}
