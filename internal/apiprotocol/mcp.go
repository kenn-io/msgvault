package apiprotocol

// MCPCapabilities describes implementation contracts, never configured accounts
// or grant contents. Route presence comes from production registration.
type MCPCapabilities struct {
	Version int                  `json:"version"`
	Routes  []MCPRouteDescriptor `json:"routes"`
	// CLIContracts names daemon CLI behavior that MCP tools reach through the
	// runCLI route, which route descriptors alone cannot show.
	CLIContracts []string `json:"cli_contracts,omitempty"`
}

// MCPCLIContractPeopleSweep means the daemon's people sweep status reports its
// provider and work batch size, and sweep runs accept --if-fingerprint.
const MCPCLIContractPeopleSweep = "people_sweep"

type MCPRouteDescriptor struct {
	OperationID       string   `json:"operation_id"`
	Method            string   `json:"method"`
	Path              string   `json:"path"`
	QueryParameters   []string `json:"query_parameters"`
	RequestProperties []string `json:"request_properties"`
}
