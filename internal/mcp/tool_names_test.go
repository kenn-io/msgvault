package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/mcptoolname"
)

func allMCPToolOptions() ServeOptions {
	opts := daemonProxyMemoryOptions()
	opts.AllowProfileWrites = true
	opts.AllowDeliveryPolicyWrites = true
	opts.AllowIdentityDecisions = true
	opts.AllowIdentityScoring = true
	opts.AllowPersonMerges = true
	opts.AllowCardDAVWrites = true
	opts.AllowCalendarWrites = true
	opts.AllowKataWrites = true
	opts.Operations = operationalTestBackend{}
	for _, definition := range fixedOperationalDefinitions() {
		opts.OperationCapabilities = append(opts.OperationCapabilities, definition.definition.name)
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, definition.family)
	}
	for _, definition := range operationCatalog(opts, nil) {
		if permission, ok := agentToolPermission(definition.name); ok {
			opts.GrantPermissions = append(opts.GrantPermissions, string(permission))
		}
	}
	return opts
}

func TestToolNames(t *testing.T) {
	opts := allMCPToolOptions()
	for _, profile := range []struct {
		name      string
		delegated bool
	}{{"owner", false}, {"delegated", true}} {
		t.Run(profile.name, func(t *testing.T) {
			profileOpts := opts
			profileOpts.DelegatedOnly = profile.delegated
			require.NoError(t, mcptoolname.Check(t.Context(), newMCPServer(profileOpts, true)))
		})
	}
}
