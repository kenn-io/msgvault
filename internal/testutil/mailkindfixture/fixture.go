// Package mailkindfixture shares synthetic mail-kind provider test data.
package mailkindfixture

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

const Accepted = `{"model":"jev-1.13.0","answers":{"transactional":{"type":"noul","noul":0.95},"kind":{"type":"choice","choice":"receipt","confidence":0.2,"probabilities":{"order":0,"shipment":0,"receipt":0.9,"invoice":0.1,"flight":0,"lodging":0,"reservation":0,"event_ticket":0,"subscription":0,"other":0}}}}`

func Config(t *testing.T, st *store.Store, grant bool) (*config.Config, string) {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Mail.KindClassification.Enabled = true
	cfg.Mail.KindClassification.CredentialEnv = "MSGVAULT_TEST_MAIL_KIND_API_KEY"
	cfg.Mail.KindClassification.RetentionDeclaration = "synthetic provider policy"
	t.Setenv(cfg.Mail.KindClassification.CredentialEnv, "synthetic-key")
	disclosure, err := cfg.Mail.KindClassification.Disclosure()
	require.NoError(t, err)
	fingerprint, err := disclosure.Fingerprint()
	require.NoError(t, err)
	if grant {
		_, _, err = st.GrantMailKindConsentContext(t.Context(), disclosure, "fixture", nil)
		require.NoError(t, err)
	}
	return cfg, fingerprint
}
