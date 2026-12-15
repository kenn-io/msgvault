package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestParcelConfig(t *testing.T) {
	require.ErrorContains(t, loadConfigTextError(t, "[parcel]\nenabled = true\n"), "account_email")
	require.ErrorContains(t, loadConfigTextError(t, "[parcel]\napi_key_env = \"KEY\"\napi_key_file = \"key\"\n"), "not both")
	require.ErrorContains(t, loadConfigTextError(t, "[parcel]\nschedule = \"invalid\"\n"), "parcel.schedule")
	t.Setenv(DefaultParcelAPIKeyEnv, "parcel-key")
	key, err := loadConfigText(t, "[parcel]\nenabled = true\naccount_email = \"user@example.test\"\n").ParcelAPIKey()
	require.NoError(t, err)
	require.Equal(t, "parcel-key", key)
}
