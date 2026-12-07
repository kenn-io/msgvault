package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type fakePersonFilesClient struct {
	metadataRequest daemonclient.PersonFileSearchOptions
	metadata        generated.PersonFileSearchHTTPResponse
}

func (f *fakePersonFilesClient) SearchPersonFiles(_ context.Context, request daemonclient.PersonFileSearchOptions) (generated.PersonFileSearchHTTPResponse, error) {
	f.metadataRequest = request
	return f.metadata, nil
}

func (f *fakePersonFilesClient) SuggestPersonFiles(context.Context, daemonclient.PersonFileSuggestionOptions) (generated.PersonFileSuggestionHTTPResponse, error) {
	return generated.PersonFileSuggestionHTTPResponse{}, errors.New("unexpected filename suggestion call in ordinary file search")
}

func (f *fakePersonFilesClient) SearchVisualAttachmentsFiltered(context.Context, daemonclient.VisualSearchOptions) (*visual.SearchResponse, error) {
	return nil, errors.New("unexpected visual search call in ordinary file search")
}

// personFilesDaemonUnreachable returns a context in which the files command
// cannot connect, and sets connected when it tries.
func personFilesDaemonUnreachable(t *testing.T, connected *bool) context.Context {
	t.Helper()
	return replacingCLIGraph(t.Context(), graphBuild(func() (personFilesClient, error) {
		*connected = true
		return nil, errors.New("connected to the daemon")
	}))
}

func TestPersonFilesDefaultsToMetadataAndForwardsStableFilters(t *testing.T) {
	assert := assert.New(t)
	client := &fakePersonFilesClient{metadata: generated.PersonFileSearchHTTPResponse{Files: []generated.PersonFileSearchRow{}}}
	command := newPersonFilesCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"40", "--direction", "from_person,group", "--after", "2026-08-01",
		"--before", "2026-08-20", "--filename", "inspection", "--mime-family", "image,pdf", "--limit", "25", "--json"})
	require.NoError(t, command.ExecuteContext(replacingCLIGraph(t.Context(), graphValue[personFilesClient](client))))
	assert.Equal(int64(40), client.metadataRequest.PersonID)
	assert.Equal([]personscope.Direction{personscope.FromPerson, personscope.Group}, client.metadataRequest.Directions)
	assert.Equal([]query.FileMIMEFamily{query.FileMIMEImage, query.FileMIMEPDF}, client.metadataRequest.MIMEFamilies)
	assert.Equal("inspection", client.metadataRequest.Filename)
	assert.Equal(25, client.metadataRequest.Limit)
	assert.Contains(output.String(), `"metadata":{"available":true}`)
}

func TestPersonFilesRejectsSemanticQueryForMetadataLane(t *testing.T) {
	connected := false
	command := newPersonFilesCommand()
	command.SetArgs([]string{"40", "--query", "diagram"})

	err := command.ExecuteContext(personFilesDaemonUnreachable(t, &connected))

	require.Error(t, err)
	require.ErrorContains(t, err, "--query requires")
	assert.False(t, connected, "lane validation must happen before opening the daemon")
}

func TestPersonFilesRejectsSharedCursorForAllLanes(t *testing.T) {
	connected := false
	command := newPersonFilesCommand()
	command.SetArgs([]string{"40", "--lane", "all", "--query", "diagram", "--cursor", "opaque"})
	err := command.ExecuteContext(personFilesDaemonUnreachable(t, &connected))
	require.Error(t, err)
	require.ErrorContains(t, err, "cursor")
	assert.False(t, connected, "cursor validation must happen before opening the daemon")
}
