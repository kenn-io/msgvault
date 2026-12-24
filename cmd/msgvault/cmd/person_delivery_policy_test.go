package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestPersonDeliveryPolicyCommands(t *testing.T) {
	for _, tc := range []struct {
		name, op   string
		args       []string
		wantPath   string
		response   any
		wantSubstr []string
	}{
		{
			name: "read account", op: "read", args: []string{"--source-id", "042"},
			wantPath:   "/api/v1/people/delivery-policy/read",
			response:   store.DeliveryPolicyState{SourceID: 42, Revision: 2, StoredPolicy: new(store.DeliverySendAllowed), EffectivePolicy: store.DeliverySendAllowed, InheritanceSource: "source", Reason: "explicit_source_default"},
			wantSubstr: []string{"SOURCE  REVISION", "42", "Account", "send_allowed"},
		},
		{
			name: "set domain", op: "set", args: []string{"--domain", "example.test", "send_allowed", "--expected-revision", "1", "--reason", "allow"},
			wantPath:   "/api/v1/people/delivery-policy/write",
			response:   store.DeliveryPolicyReceipt{After: store.DeliveryPolicyState{Domain: "example.test", Revision: 2, StoredPolicy: new(store.DeliverySendAllowed), EffectivePolicy: store.DeliverySendAllowed, InheritanceSource: "domain", Reason: "explicit_domain_default"}},
			wantSubstr: []string{"DOMAIN", "example.test", "Domain", "send_allowed"},
		},
		{
			name: "clear account", op: "clear", args: []string{"--source-id", "042", "--expected-revision", "2", "--reason", "restore"},
			wantPath:   "/api/v1/people/delivery-policy/write",
			response:   store.DeliveryPolicyReceipt{After: store.DeliveryPolicyState{SourceID: 42, Revision: 3, EffectivePolicy: store.DeliveryDraftOnly, InheritanceSource: "system_default", Reason: "draft_required"}},
			wantSubstr: []string{"SOURCE  REVISION", "42", "Default", "comment replies and calendar guest notifications aren't blocked here"},
		},
		{
			name: "read human with lapsed reason", op: "read",
			args:     []string{"uid-1", "--endpoint", "alice@example.test"},
			wantPath: "/api/v1/people/delivery-policy/read",
			response: store.DeliveryPolicyState{
				PersonUID: "uid-1", Endpoint: "alice@example.test", Revision: 4,
				StoredPolicy: new(store.DeliverySendAllowed), EffectivePolicy: store.DeliveryDraftOnly,
				InheritanceSource: "contact_method", Reason: "binding_changed",
			},
			wantSubstr: []string{"Address", "Address changed; approve again"},
		},
		{
			name: "set JSON with person-all-routes", op: "set",
			args:     []string{"uid-1", "send_allowed", "--expected-revision", "2", "--reason", "owner ok", "--person-all-routes", "--json"},
			wantPath: "/api/v1/people/delivery-policy/write",
			response: store.DeliveryPolicyReceipt{
				After: store.DeliveryPolicyState{
					PersonUID: "uid-1", Revision: 3, StoredPolicy: new(store.DeliverySendAllowed),
					EffectivePolicy: store.DeliverySendAllowed, InheritanceSource: "person_default", Reason: "explicit_person_default",
				},
			},
			wantSubstr: []string{`"effective_policy":"send_allowed"`, `"revision":3`},
		},
		{
			name: "clear human", op: "clear",
			args:     []string{"uid-1", "--endpoint", "alice@example.test", "--expected-revision", "3", "--reason", "revoke"},
			wantPath: "/api/v1/people/delivery-policy/write",
			response: store.DeliveryPolicyReceipt{
				After: store.DeliveryPolicyState{
					PersonUID: "uid-1", Endpoint: "alice@example.test", Revision: 4,
					EffectivePolicy: store.DeliveryDraftOnly, InheritanceSource: "system_default", Reason: "draft_required",
				},
			},
			wantSubstr: []string{"draft_only", "Default"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			var gotPath string
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				decoder := json.NewDecoder(r.Body)
				decoder.UseNumber()
				assert.NoError(decoder.Decode(&gotBody))
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(json.NewEncoder(w).Encode(tc.response))
			}))
			t.Cleanup(srv.Close)

			state := newInvocation()
			state.cfg = config.NewDefaultConfig()
			state.cfg.HomeDir = t.TempDir()
			state.cfg.Data.DataDir = state.cfg.HomeDir
			state.cfg.Remote.URL = srv.URL
			state.cfg.Remote.APIKey = "test-key"
			state.cfg.Remote.AllowInsecure = true

			command := newPersonDeliveryPolicyCommand(tc.op)
			var out bytes.Buffer
			command.SetOut(&out)
			command.SetErr(&out)
			command.SetArgs(tc.args)
			command.SetContext(withInvocation(t.Context(), state))

			require.NoError(command.Execute())
			assert.Equal(tc.wantPath, gotPath)
			for _, sub := range tc.wantSubstr {
				assert.Contains(out.String(), sub)
			}
			switch tc.args[0] {
			case "--source-id", "--domain":
				assert.NotContains(gotBody, "person_uid")
				assert.NotContains(gotBody, "scope_acknowledgement")
				if tc.op != "clear" {
					assert.NotContains(out.String(), "REASON")
				}
				if tc.args[0] == "--domain" {
					assert.Equal("example.test", gotBody["domain"])
					assert.Equal("send_allowed", gotBody["policy"])
				} else {
					assert.Equal(json.Number("42"), gotBody["source_id"])
				}
			default:
				if tc.op == "set" {
					assert.Equal(store.DeliveryPersonAllRoutes, gotBody["scope_acknowledgement"])
				}
			}
			if tc.op == "clear" {
				assert.Equal(true, gotBody["clear"])
			}
		})
	}
}

func TestPersonDeliveryPolicyRejectsMixedTargets(t *testing.T) {
	for _, args := range [][]string{
		{}, {"uid", "--endpoint="}, {"--source-id", "0"}, {"--domain="}, {"uid", "--domain", "example.test"},
		{"--domain", "example.test", "--source-id", "1"}, {"--source-id", "1", "--endpoint", "a@example.test"},
		{"--domain", "example.test", "--person-all-routes"},
		{"--domain", "example.test", "--domain", "sub.example.test"},
		{"--source-id", "41", "--source-id", "42"}, {"--source-id", "41,42"},
	} {
		command := newPersonDeliveryPolicyCommand("set")
		err := command.ParseFlags(append(args, "send_allowed"))
		if err == nil {
			err = command.ValidateArgs(command.Flags().Args())
		}
		require.Error(t, err, args)
	}
}
