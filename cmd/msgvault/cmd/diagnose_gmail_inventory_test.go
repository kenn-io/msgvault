package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/gmail/inventory"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/gmailtest"
)

// serial: daemon subprocess marker and synthetic DefaultTransport are global.
func TestDiagnoseGmailInventoryCommand(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource(sourceTypeGmail, "inventory@example.test")
	require.NoError(err)
	gmailtest.Message(t, st, source.ID, "d")
	partial := false
	factory := gmailtest.Provider(t, func(req *http.Request) (string, error) {
		if strings.HasSuffix(req.URL.Path, "/profile") {
			return gmailtest.Profile("100"), nil
		}
		next := ""
		if partial {
			next = "second"
		}
		return gmailtest.Page([]string{"c", "b"}, next)
	})
	dsn := inventoryFixtureDSN(t, st)
	deps := gmailInventoryDeps{openStore: func(ctx context.Context) (*store.Store, func(), error) {
		reader, openErr := store.OpenReadOnlyContext(ctx, dsn)
		if openErr != nil {
			return nil, nil, openErr
		}
		if schemaErr := reader.ValidateSchemaContext(ctx); schemaErr != nil {
			_ = reader.Close()
			return nil, nil, schemaErr
		}
		return reader, func() { _ = reader.Close() }, nil
	}, newClient: factory}
	for _, jsonOut := range []bool{false, true} {
		command := newDiagnoseGmailInventoryCmd(deps)
		command.SetContext(context.WithValue(testInvocationContext(t.Context(), sourceTestConfig(t), invocationOptions{}), openArchiveKey{}, openArchive{}))
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(io.Discard)
		args := []string{"--source-id", strconv.FormatInt(source.ID, 10), "--limit", "1"}
		if jsonOut {
			args = append(args, "--json")
		}
		command.SetArgs(args)
		require.NoError(command.Execute())
		t.Logf("Synthetic JSON=%t output:\n%s", jsonOut, output.String())
		if jsonOut {
			var result inventory.Result
			require.NoError(json.Unmarshal(output.Bytes(), &result))
			assert.Equal(1, result.RemoteOnly.Omitted)
		} else {
			assert.Contains(output.String(), "Gmail present, locally absent: 2\n  b\n  ... 1 IDs omitted")
			assert.Contains(output.String(), "may be retained history): 1\n  d")
		}
	}
	partial = true
	command := newDiagnoseGmailInventoryCmd(deps)
	command.SetContext(context.WithValue(testInvocationContext(t.Context(), sourceTestConfig(t), invocationOptions{}), openArchiveKey{}, openArchive{}))
	var incomplete bytes.Buffer
	command.SetOut(&incomplete)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"--source-id", strconv.FormatInt(source.ID, 10), "--max-pages", "1", "--json"})
	require.Error(command.Execute())
	var incompleteResult inventory.Result
	require.NoError(json.Unmarshal(incomplete.Bytes(), &incompleteResult))
	assert.Equal("partial", incompleteResult.Status)
	assert.Nil(incompleteResult.LocalNotObserved)
	assert.Equal(1, incompleteResult.LocalUnassessed)
}

func TestDiagnoseGmailInventoryRejectsInvalidArguments(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing_source", nil},
		{"zero_source", []string{"--source-id", "0"}},
		{"negative_source", []string{"--source-id", "-1"}},
		{"negative_limit", []string{"--source-id", "1", "--limit", "-1"}},
		{"zero_timeout", []string{"--source-id", "1", "--timeout", "0s"}},
		{"negative_timeout", []string{"--source-id", "1", "--timeout", "-1s"}},
		{"zero_messages", []string{"--source-id", "1", "--max-messages", "0"}},
		{"negative_messages", []string{"--source-id", "1", "--max-messages", "-1"}},
		{"too_many_messages", []string{"--source-id", "1", "--max-messages", "10000001"}},
		{"zero_pages", []string{"--source-id", "1", "--max-pages", "0"}},
		{"negative_pages", []string{"--source-id", "1", "--max-pages", "-1"}},
		{"too_many_pages", []string{"--source-id", "1", "--max-pages", "1000001"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			var opened, clients int
			deps := gmailInventoryDeps{
				openStore: func(context.Context) (*store.Store, func(), error) {
					opened++
					return nil, nil, errors.New("unexpected archive open")
				},
				newClient: func(context.Context, *store.Source) (gmail.API, error) {
					clients++
					return nil, errors.New("unexpected Gmail client creation")
				},
			}
			command := newDiagnoseGmailInventoryCmd(deps)
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetErr(io.Discard)
			command.SetArgs(append(tc.args, "--json"))
			err := command.ExecuteContext(t.Context())
			require.Error(err)
			assert.Zero(opened, "invalid arguments must be rejected before archive access")
			assert.Zero(clients, "invalid arguments must be rejected before Gmail access")
			assert.NotContains(output.String(), "Gmail inventory for source", "usage help is allowed, an inventory report is not")
			assert.NotContains(output.String(), `"source_id":`, "invalid arguments must not emit a JSON inventory report")
			assert.NotContains(output.String(), `"status":`)
			assert.ErrorContains(err, "require a positive --source-id")
		})
	}
}

func inventoryFixtureDSN(t *testing.T, st *store.Store) string {
	t.Helper()
	if st.IsPostgreSQL() {
		dsn, err := url.Parse(os.Getenv("MSGVAULT_TEST_DB"))
		require.NoError(t, err)
		var database, schema string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT current_database(), current_schema()").Scan(&database, &schema))
		dsn.Path = "/" + database
		query := dsn.Query()
		query.Set("search_path", schema+",public")
		dsn.RawQuery = query.Encode()
		return dsn.String()
	}
	var seq int
	var name, path string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&seq, &name, &path))
	return path
}
