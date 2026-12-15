package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParcelConfig(t *testing.T) {
	for _, tc := range []struct{ name, config, message string }{
		{"missing account", "[parcel]\nenabled = true\n", "account_email"},
		{"conflicting keys", "[parcel]\napi_key_env = \"KEY\"\napi_key_file = \"key\"\n", "not both"},
		{"invalid schedule", "[parcel]\nschedule = \"invalid\"\n", "parcel.schedule"},
	} {
		t.Run(tc.name, func(t *testing.T) { require.ErrorContains(t, loadConfigTextError(t, tc.config), tc.message) })
	}
	t.Run("default key environment", func(t *testing.T) {
		t.Setenv(DefaultParcelAPIKeyEnv, "parcel-key")
		key, err := loadConfigText(t, "[parcel]\nenabled = true\naccount_email = \"user@example.test\"\n").ParcelAPIKey()
		require.NoError(t, err)
		require.Equal(t, "parcel-key", key)
	})
}
