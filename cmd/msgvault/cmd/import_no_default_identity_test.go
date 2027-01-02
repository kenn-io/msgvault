package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImportNoDefaultIdentity(t *testing.T) {
	const phone = "+15550000001"
	const messenger = "test.user@facebook.messenger"
	xml := filepath.Join(t.TempDir(), "messages.xml")
	require.NoError(t, os.WriteFile(xml, []byte(`<smses>
 <sms address="+15550000002" date="1717214400000" type="1" body="hello"/>
</smses>`), 0600))
	export := writeIMazingCSVCommandFixture(t)
	for _, tc := range []struct {
		sourceType, owner string
		args              []string
	}{
		{"synctech_sms", phone, []string{"import-synctech-sms", "--owner-phone=" + phone, xml}},
		{"imazing_csv", phone, []string{"import-imazing-csv", "--me=" + phone, "--timezone=UTC", export}},
		{"facebook_messenger", messenger, []string{"import-messenger", "--me=" + messenger, messengerJSONFixture}},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			f := newDaemonImportFixture(t)
			_, stderr, err := f.run(t.Context(), append([]string{tc.args[0], "--no-default-identity"}, tc.args[1:]...)...)
			require.NoError(t, err, stderr)
			f.source(t, tc.sourceType, tc.owner)
			assert.Zero(t, f.count(t, "account_identities"))
		})
	}
}
