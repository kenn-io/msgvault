package bridge

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/msgvault/internal/beeper/wire"
)

func TestProviderUserIDNamespacesEveryForm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		serviceSlug string
		accountID   string
		scopeKind   *string
		scopeValue  *string
		user        *wire.User
		want        string
	}{
		{
			name:        "provider native id wins and is service namespaced",
			serviceSlug: "signal",
			accountID:   "signal",
			user: &wire.User{
				ID:  "@signal_alice-uuid:beeper.local",
				Raw: json.RawMessage(`{"id":"@signal_alice-uuid:beeper.local","providerID":"alice-uuid"}`),
			},
			want: "provider:6:signal:7:account:6:signal:10:alice-uuid",
		},
		{
			name:        "beeper user id is the fallback anchor",
			serviceSlug: "signal",
			accountID:   "signal-account",
			user:        &wire.User{ID: "@signal_alice-uuid:beeper.local"},
			want:        "beeper:14:signal-account:31:@signal_alice-uuid:beeper.local",
		},
		{
			name:        "unclassified service falls back rather than emitting a bare id",
			serviceSlug: "",
			accountID:   "mystery-account",
			user: &wire.User{
				ID:  "@alice:beeper.local",
				Raw: json.RawMessage(`{"id":"@alice:beeper.local","providerID":"alice-uuid"}`),
			},
			want: "beeper:15:mystery-account:19:@alice:beeper.local",
		},
		{
			name:        "blank native id is ignored",
			serviceSlug: "signal",
			accountID:   "signal-account",
			user: &wire.User{
				ID:  "@alice:beeper.local",
				Raw: json.RawMessage(`{"providerID":"   "}`),
			},
			want: "beeper:14:signal-account:19:@alice:beeper.local",
		},
		{
			name:        "non-string native id is ignored",
			serviceSlug: "signal",
			accountID:   "signal-account",
			user: &wire.User{
				ID:  "@alice:beeper.local",
				Raw: json.RawMessage(`{"providerID":42}`),
			},
			want: "beeper:14:signal-account:19:@alice:beeper.local",
		},
		{name: "nil user has no anchor", serviceSlug: "signal", user: nil, want: ""},
		{name: "empty id has no anchor", serviceSlug: "signal", user: &wire.User{}, want: ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal(test.want, ProviderUserIDScoped(
				test.serviceSlug, test.accountID, test.scopeKind, test.scopeValue, test.user))
		})
	}
}

func TestProviderUserIDUsesOnlyDocumentedProviderID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	user := &wire.User{
		ID:  "@slack_alice:beeper.local",
		Raw: json.RawMessage(`{"providerUserID":"wrong-key","networkUserID":"also-wrong"}`),
	}
	assert.Equal("beeper:13:slack-account:25:@slack_alice:beeper.local",
		ProviderUserIDScoped("slack", "slack-account", new("account"), new("slack-account"), user),
		"undocumented raw fields must never become automatic identity keys")
}

func TestProviderUserIDNamespacesNativeIDByObservedScope(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	user := &wire.User{
		ID:  "@slack_alice:beeper.local",
		Raw: json.RawMessage(`{"providerID":"same-native-id"}`),
	}
	assert.Equal("provider:5:slack:7:account:11:workspace-a:14:same-native-id",
		ProviderUserIDScoped("slack", "account-a", new("account"), new("workspace-a"), user))
	assert.Equal("provider:5:slack:7:account:11:workspace-b:14:same-native-id",
		ProviderUserIDScoped("slack", "account-b", new("account"), new("workspace-b"), user))
}

func TestBridgePrefixAndMatrixServerFromUserID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		userID     string
		wantBridge string
		wantServer string
	}{
		{userID: "@signal_alice-uuid:beeper.local", wantBridge: "signal", wantServer: "beeper.local"},
		{userID: "@googlechat_alice:beeper.local", wantBridge: "googlechat", wantServer: "beeper.local"},
		{userID: "@example-bridge_alice:beeper.local", wantBridge: "example-bridge", wantServer: "beeper.local"},
		{userID: "@alice:example.org", wantBridge: "", wantServer: "example.org"},
		{userID: "@15550100001:local-whatsapp.localhost", wantBridge: "", wantServer: "local-whatsapp.localhost"},
		{userID: "@_alice:beeper.local", wantBridge: "", wantServer: "beeper.local"},
		{userID: "@Signal_alice:beeper.local", wantBridge: "", wantServer: "beeper.local"},
		{userID: "alice", wantBridge: "", wantServer: ""},
		{userID: "", wantBridge: "", wantServer: ""},
	}
	for _, test := range tests {
		t.Run(test.userID, func(t *testing.T) {
			assert := assert.New(t)
			assert.Equal(test.wantBridge, bridgePrefixFromUserID(test.userID), "bridge prefix")
			assert.Equal(test.wantServer, matrixServerFromUserID(test.userID), "matrix server")
		})
	}
}

func TestTelegramSharedKey(t *testing.T) {
	for _, test := range []struct {
		name, service, id, raw, want string
	}{
		{"native", "telegram", "@alice:beeper.local", `{"providerID":"482111"}`, "provider:8:telegram:7:service:0::6:482111"},
		{"localpart", "telegram", "@telegram_482111:beeper.local", "", "provider:8:telegram:7:service:0::6:482111"},
		{"invalid native falls back", "telegram", "@telegram_482111:beeper.local", `{"providerID":"invalid"}`, "provider:8:telegram:7:service:0::6:482111"},
		{"non numeric", "telegram", "@telegram_alice:beeper.local", `{"providerID":"channel-482111"}`, ""},
		{"channel ghost", "telegram", "@telegram_channel-482111:beeper.local", "", ""},
		{"bare localpart", "telegram", "@482111:beeper.local", "", ""},
		{"other service", "discord", "@telegram_482111:beeper.local", `{"providerID":"482111"}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, TelegramSharedKey(test.service, &wire.User{ID: test.id, Raw: []byte(test.raw)}))
		})
	}
	for _, localpart := range []string{"-2", "2:server", "２"} {
		t.Run("localpart="+localpart, func(t *testing.T) {
			assert.Empty(t, TelegramUserKey(localpart))
		})
	}
}
