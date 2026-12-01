package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func runInstructionCommand(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newPersonInstructionsCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	cmd.SetContext(ctx)
	err := cmd.Execute()
	return output.String(), err
}

type instructionOutputErrorWriter struct {
	err error
}

func (w instructionOutputErrorWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestWriteInstructionCLIRowsWrapsFlushError(t *testing.T) {
	require := require.New(t)
	writeErr := errors.New("output closed")
	cmd := newPersonInstructionsCommand()
	cmd.SetOut(instructionOutputErrorWriter{err: writeErr})

	err := writeInstructionCLIRows(cmd, nil)

	require.ErrorContains(err, "flush instruction table")
	require.ErrorIs(err, writeErr)
}

func TestWriteInstructionCLIRowsFormatsContactScopes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cmd := newPersonInstructionsCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	rows := []store.PersonInstruction{
		{ID: 1, PersonID: 42, ScopeKey: `{"address_kind":"email","normalized_value":"alice@example.com"}`},
		{ID: 2, PersonID: 42, ScopeKey: `{"address_kind":"username","service_id":11,"scope_kind":"network","scope_value":"irc.example.test","normalized_value":"alice"}`},
		{ID: 3, PersonID: 42, ScopeKey: `{"address_kind":"username","service_id":12,"scope_kind":"workspace","scope_value":"team.example.test","normalized_value":"alice"}`},
		{ID: 4, PersonID: 42, ScopeMissing: true, ScopeKey: `{"address_kind":"phone","normalized_value":"+12025550123"}`},
	}

	require.NoError(writeInstructionCLIRows(cmd, rows))

	assert.Contains(output.String(), "email: alice@example.com")
	assert.Contains(output.String(), "username: alice (service #11) (network irc.example.test)")
	assert.Contains(output.String(), "username: alice (service #12) (workspace team.example.test)")
	assert.Contains(output.String(), "phone: +12025550123 (missing)")
}

func TestPersonInstructionsAddListRevokeThroughDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	participant, err := st.EnsureParticipantByIdentifier("email", "alice@example.com", "alice")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	var requests atomic.Int64
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); srv.Router().ServeHTTP(w, r) }))
	t.Cleanup(httpSrv.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: httpSrv.URL, AllowInsecure: true}})
	personID := strconv.FormatInt(person.ID, 10)
	point, err := st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "alice.work@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
	require.NoError(err)
	until := time.Now().UTC().AddDate(0, 0, 2).Format(time.DateOnly)

	for _, args := range [][]string{
		{"add", personID, "--kind", "timing", "--text", "avoid calls", "--until", ""},
		{"add", personID, "--kind", "fax", "--text", "avoid calls"},
		{"add", personID, "--kind", "timing", "--text", "avoid calls", "--until", time.Now().UTC().AddDate(0, 0, 185).Format(time.DateOnly)},
	} {
		_, err := runInstructionCommand(ctx, t, args...)
		require.Error(err)
	}
	assert.Positive(requests.Load())
	output, err := runInstructionCommand(ctx, t, "add", personID, "--kind", "address_as", "--text", "call me iPhone", "--value", "Vee", "--contact-point", strconv.FormatInt(point.Envelope.ID, 10), "--until", until)
	require.NoError(err)
	assert.Contains(output, "address_as")
	assert.Contains(output, "active")
	assert.Contains(output, "call me iPhone")
	assert.Contains(output, "VALID UNTIL")
	assert.Contains(output, until+"T00:00:00Z")
	rows, err := st.ListPersonInstructionsContext(t.Context(), person.ID, store.PersonInstructionFilter{})
	require.NoError(err)
	require.Len(rows, 1)
	require.NotNil(rows[0].ContactPointID)
	assert.Equal(point.Envelope.ID, *rows[0].ContactPointID)
	require.NotNil(rows[0].ValidUntil)
	assert.Equal(until+"T00:00:00Z", rows[0].ValidUntil.Format(time.RFC3339))

	output, err = runInstructionCommand(ctx, t, "list", personID)
	require.NoError(err)
	assert.Contains(output, "ID")
	assert.Contains(output, "call me iPhone")
	assert.NotContains(output, "call me iphone")
	assert.Contains(output, until+"T00:00:00Z")
	output, err = runInstructionCommand(ctx, t, "get", strconv.FormatInt(rows[0].ID, 10))
	require.NoError(err)
	assert.Contains(output, until+"T00:00:00Z")
	output, err = runInstructionCommand(ctx, t, "revoke", strconv.FormatInt(rows[0].ID, 10), "--reason", "changed", "--revision", "1", "--reason", "Owner confirmed wording")
	require.NoError(err)
	assert.Contains(output, "revoked")
	row, err := st.GetPersonInstructionContext(t.Context(), rows[0].ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusRevoked, row.Status)
	output, err = runInstructionCommand(ctx, t, "list", personID, "--all", "--json")
	require.NoError(err)
	assert.Contains(output, `"revoked"`)
	added, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindAddressAs, Text: "Call me Val!", ValueText: "Val", Actor: "owner"})
	require.NoError(err)
	output, err = runInstructionCommand(ctx, t, "get", strconv.FormatInt(added.ID, 10))
	require.NoError(err)
	assert.Contains(output, "Call me Val!")
	assert.Contains(output, "REVISION")
	output, err = runInstructionCommand(ctx, t, "confirm", strconv.FormatInt(added.ID, 10), "--revision", "1")
	require.NoError(err)
	assert.Contains(output, "Suggested: save 'Val' as a nickname")
	_, err = runInstructionCommand(ctx, t, "revoke", strconv.FormatInt(added.ID, 10), "--revision", "1")
	require.Error(err, "the revision the owner saw must conflict after confirmation")
	_, err = runInstructionCommand(ctx, t, "confirm", strconv.FormatInt(added.ID, 10), "--revision", "2", "--text", "")
	require.Error(err, "explicit empty edit must not disappear")
	current, err := st.GetPersonInstructionContext(t.Context(), added.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusActive, current.Status)
	assert.Equal("Call me Val!", current.Text)
	_, err = runInstructionCommand(ctx, t, "unsure", strconv.FormatInt(added.ID, 10), "--revision", "2")
	require.NoError(err)
	current, err = st.GetPersonInstructionContext(t.Context(), added.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusActive, current.Status)
	assert.Equal(personfacts.InstructionReviewUnsure, current.ReviewState)
	output, err = runInstructionCommand(ctx, t, "reject", strconv.FormatInt(added.ID, 10), "--revision", "3")
	require.NoError(err)
	assert.Contains(output, "rejected")
	current, err = st.GetPersonInstructionContext(t.Context(), added.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusRejected, current.Status)

	profile, err := st.GetPersonProfileContext(t.Context(), person.ID)
	require.NoError(err)
	for _, name := range profile.Names {
		assert.NotEqual(store.PersonNameNickname, name.NameKind)
	}
}

func TestPersonInstructionsReviewIdentifiesPersonAndScopeThroughDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	var instructions []*store.PersonInstruction
	expectedScopeByID := make(map[int64]string)
	for _, name := range []string{"alice", "bob"} {
		participant, err := st.EnsureParticipantByIdentifier("email", name+"@example.com", name)
		require.NoError(err)
		person, _, err := st.CreatePersonFromParticipant(participant)
		require.NoError(err)
		row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindTiming, Text: "no calls before 9am", Actor: "owner"})
		require.NoError(err)
		instructions = append(instructions, row)
		expectedScopeByID[row.ID] = "person"
		if name == "bob" {
			for _, address := range []string{"bob.work@example.com", "bob.home@example.com"} {
				point, err := st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: address, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
				require.NoError(err)
				row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindAvoidAddress, Text: "do not use this address", ContactPointID: &point.Envelope.ID, Actor: "owner"})
				require.NoError(err)
				instructions = append(instructions, row)
				expectedScopeByID[row.ID] = "email: " + address
			}
		}
	}
	// Merge reconciliation flags existing instructions for owner review.
	_, err := st.DB().ExecContext(t.Context(), `UPDATE person_instructions SET review_state='merged'`)
	require.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	httpSrv := httptest.NewServer(srv.Router())
	t.Cleanup(httpSrv.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: httpSrv.URL, AllowInsecure: true}})
	output, err := runInstructionCommand(ctx, t, "review")
	require.NoError(err)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	require.Len(lines, len(instructions)+1)
	assert.Equal([]string{"ID", "REVISION", "PERSON", "SCOPE", "KIND", "STATUS", "REVIEW", "VALID", "UNTIL", "VALUE", "TEXT"}, strings.Fields(lines[0]))
	for _, row := range instructions {
		var fields []string
		var rowLine string
		for _, line := range lines[1:] {
			candidate := strings.Fields(line)
			if candidate[0] == strconv.FormatInt(row.ID, 10) {
				fields = candidate
				rowLine = line
				break
			}
		}
		require.GreaterOrEqual(len(fields), 3)
		assert.Equal(strconv.FormatInt(row.PersonID, 10), fields[2])
		assert.Contains(rowLine, expectedScopeByID[row.ID])
	}
}
