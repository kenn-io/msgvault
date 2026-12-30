package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func TestDocbankAttachmentStatusCLI(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           []string
		method, path   string
		status         int
		response, want string
	}{
		{
			name: "text", args: []string{"attachments", "status"},
			method: http.MethodGet, path: "/api/v1/integrations/docbank/attachments", status: http.StatusOK,
			response: `{"state":"running","upload_consent":true,"folder":"/msgvault","counts":{"delivered":1,"sending":4,"remaining":2,"failed":3,"reasons":{"forbidden":3,"retrying":4}}}`,
			want:     "Folder: /msgvault\nDelivered: 1\nSending: 4\nFiles left to examine: 2\nFailed: 3\nforbidden: 3\nretrying: 4",
		},
		{
			name: "processing", args: []string{"attachments", "status"},
			method: http.MethodGet, path: "/api/v1/integrations/docbank/attachments", status: http.StatusOK,
			response: `{"state":"running","upload_consent":true,"folder":"/msgvault","counts":{"delivered":9,"sending":0,"remaining":0,"failed":0,"reasons":{}},"last_error":"upload unavailable","processing":{"profile":"documents","waiting":3,"requested":1,"extracted":2,"outcomes":{"provider_timeout":1,"unsupported_format":2}}}`,
			want:     "Last error: upload unavailable\nDocument profile: documents\nText extracted: 2\nProcessing: 1\nWaiting: 3\nWithout text (provider_timeout): 1\nWithout text (unsupported_format): 2",
		},
		{
			name: "no_counts", args: []string{"attachments", "status"},
			method: http.MethodGet, path: "/api/v1/integrations/docbank/attachments", status: http.StatusOK,
			response: `{"state":"running","upload_consent":false,"folder":"/msgvault"}`,
			want:     "State: running",
		},
		{
			name: "json", args: []string{"attachments", "status", "--json"},
			method: http.MethodGet, path: "/api/v1/integrations/docbank/attachments", status: http.StatusOK,
			response: `{"state":"running","upload_consent":true,"folder":"/msgvault","counts":{"delivered":1,"sending":4,"remaining":2,"failed":3,"reasons":{"forbidden":3,"retrying":4}},"last_error":"upload failed","processing":{"profile":"documents","waiting":0,"requested":0,"extracted":1,"outcomes":{}}}`,
			want:     `"last_error":"upload failed"`,
		},
		{
			name: "backfill", args: []string{"attachments", "backfill"},
			method: http.MethodPost, path: "/api/v1/integrations/docbank/attachments/backfill", status: http.StatusAccepted,
			response: `{"status":"scheduled"}`,
			want:     "Attachment mirror backfill scheduled.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(tc.method, r.Method)
				assert.Equal(tc.path, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer daemon.Close()
			command := newDocbankCmd(func(context.Context) (*daemonclient.Client, func(), error) {
				client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
				return client, func() {
					if client != nil {
						_ = client.Close()
					}
				}, err
			})
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetArgs(tc.args)
			require.NoError(command.ExecuteContext(t.Context()))
			assert.Contains(output.String(), tc.want)
		})
	}
}
