package mcp

import (
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"go.kenn.io/msgvault/internal/mcp/contract"
)

type SweepUsage struct {
	Requests              int   `json:"requests"`
	InputTokens           int64 `json:"input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	EstimatedCostMicroUSD int64 `json:"estimated_cost_microusd"`
}
type SweepStatus struct {
	Enabled             bool       `json:"enabled"`
	Schedule            string     `json:"schedule"`
	DirtyCount          int        `json:"dirty_count"`
	LeasedCount         int        `json:"leased_count"`
	RetryCount          int        `json:"retry_count"`
	OldestDirtyAt       *time.Time `json:"oldest_dirty_at,omitempty"`
	JournalHighWater    int64      `json:"journal_high_water"`
	CursorHighWater     int64      `json:"cursor_high_water"`
	ProgramFingerprint  string     `json:"program_fingerprint,omitempty"`
	CatalogFingerprint  string     `json:"catalog_fingerprint,omitempty"`
	ProviderFingerprint string     `json:"provider_fingerprint,omitempty"`
	Provider            string     `json:"provider,omitempty"`
	WorkBatchSize       int        `json:"work_batch_size,omitempty"`
	LastFailure         string     `json:"last_failure,omitempty"`
}
type SweepRun struct {
	RunID           string     `json:"run_id"`
	PeopleAttempted int        `json:"people_attempted"`
	PeopleSucceeded int        `json:"people_succeeded"`
	ProjectedWrites int        `json:"projected_writes"`
	Usage           SweepUsage `json:"usage"`
}
type SweepHistoryRun struct {
	Kind            string     `json:"kind"`
	Mode            string     `json:"mode"`
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	Successes       int        `json:"successes"`
	Failures        int        `json:"failures"`
	ProjectedWrites int        `json:"projected_writes"`
	Usage           SweepUsage `json:"usage"`
}
type SweepHistoryAttempt struct {
	PersonID        int64      `json:"person_id"`
	Status          string     `json:"status"`
	FailureClass    string     `json:"failure_class,omitempty"`
	SeedCount       int        `json:"seed_count"`
	ContextCount    int        `json:"context_count"`
	ClaimCount      int        `json:"claim_count"`
	DecisionCount   int        `json:"decision_count"`
	ProjectedWrites int        `json:"projected_writes"`
	Usage           SweepUsage `json:"usage"`
	LatencyMS       int64      `json:"latency_ms"`
}
type SweepHistory struct {
	Runs     []SweepHistoryRun     `json:"runs"`
	Attempts []SweepHistoryAttempt `json:"attempts"`
}

func peopleSweepDefinitions() []operationalDefinition {
	person := func() *jsonschema.Schema { return safeIDSchema("Tracked durable person ID") }
	return []operationalDefinition{
		newOperationalDefinition("get_people_sweep_status", "Read redacted people sweep status. Maintenance may return operation_in_progress; retry later.", OperationFamilySweep, closedObject(map[string]*jsonschema.Schema{}), outputSchemaFor[SweepStatus](), false),
		newOperationalDefinition("list_people_sweep_history", "Read redacted sweep history, optionally for a configured provider. Maintenance may return operation_in_progress; retry later.", OperationFamilySweep, closedObject(map[string]*jsonschema.Schema{contract.ArgPersonID: person(), contract.ArgLimit: boundedIntegerSchema("Maximum runs and attempts", 1, 200), "provider": stringSchema("Configured provider profile name")}), outputSchemaFor[SweepHistory](), false),
		newOperationalDefinition("run_people_sweep", "Run bounded people maintenance with the daemon's configured provider and existing consent. Pass provider_fingerprint from get_people_sweep_status and a limit up to its work_batch_size. Requires approval; the run is refused before any work with provider_changed if the provider no longer matches.", OperationFamilySweep, closedObject(map[string]*jsonschema.Schema{
			contract.ArgPersonID:   person(),
			contract.ArgLimit:      {Type: "integer", Minimum: new(float64(1)), Description: "Maximum people to process, at most work_batch_size"},
			"backstop":             {Type: "boolean"},
			"provider_fingerprint": stringSchema("provider_fingerprint from get_people_sweep_status"),
		}, "provider_fingerprint", contract.ArgLimit), outputSchemaFor[SweepRun](), true),
	}
}
