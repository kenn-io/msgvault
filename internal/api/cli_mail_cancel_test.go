package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

type canceledMailRunner struct{ *mockStore }

func (r *canceledMailRunner) RunCLICommand(ctx context.Context, _ CLIRunRequest, _ func(CLIRunEvent) error) error {
	return ctx.Err()
}

func TestCLIRunCanceledBeforeMailImportStarts(t *testing.T) {
	for _, command := range []string{"import-mbox", "import-pst", "import-eml"} {
		t.Run(command, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &canceledMailRunner{&mockStore{}}, Logger: slog.New(slog.DiscardHandler)})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/cli/run", bytes.NewBufferString(`{"args":["`+command+`"]}`))
			rec := httptest.NewRecorder()
			srv.handleCLIRun(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			if command == "import-eml" {
				assert.NotContains(t, rec.Body.String(), `"interrupted"`)
			} else {
				assert.Contains(t, rec.Body.String(), `"type":"outcome","data":"interrupted"`)
			}
			assert.Contains(t, rec.Body.String(), `"type":"error","error":"context canceled"`)
			if command != "import-eml" {
				assert.Less(t, bytes.Index(rec.Body.Bytes(), []byte(`"type":"outcome"`)), bytes.Index(rec.Body.Bytes(), []byte(`"type":"error"`)))
			}
		})
	}
}
