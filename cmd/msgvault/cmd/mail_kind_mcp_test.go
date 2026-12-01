package cmd

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func TestMailKindMCPRequiresSupportingDaemon(t *testing.T) {
	for _, version := range []string{"5.80.0", "5.81.0", "5.82.0"} {
		t.Run(version, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"status":"ok","api_schema_version":%q}`, version)
					return
				}
				http.NotFound(w, r)
			}))
			defer daemon.Close()
			client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
			require.NoError(t, err)
			defer func() { assert.NoError(t, client.Close()) }()
			opts := daemonMCPServeOptions(t.Context(), client, nil)
			if version == "5.80.0" {
				assert.Nil(t, opts.MailKind)
			} else {
				assert.NotNil(t, opts.MailKind)
			}
		})
	}
}
