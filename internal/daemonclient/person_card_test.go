package daemonclient_test

import (
	"fmt"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGetPersonCardEndToEndRoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	f := storetest.New(t)
	now := time.Now().UTC()
	const alex = "alex@example.test"
	f.PersistEmail(storetest.EmailSpec{From: storetest.OwnerAddress, To: []string{alex}, Subject: "Intro", Body: "Hi Alex", SentAt: now.Add(-10 * 24 * time.Hour)})
	anchor := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{storetest.OwnerAddress}, Subject: "Q3 Contract", Body: "Can you confirm the dates?", SentAt: now.Add(-4 * 24 * time.Hour)})

	partID, err := f.Store.EmailParticipantContext(ctx, alex)
	require.NoError(err)
	require.Positive(partID)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, partID)
	require.NoError(err)
	name := "Alex Example"
	_, err = f.Store.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, &name)
	require.NoError(err)
	_, err = f.Store.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: alex,
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	cfg := config.NewDefaultConfig()
	cfg.Server.APIKey = "person-card-client-key"
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: cfg,
		Store:  f.Store,
		Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)

	client, err := daemonclient.New(daemonclient.Config{
		URL:           server.URL,
		APIKey:        cfg.Server.APIKey,
		AllowInsecure: true,
		Context:       ctx,
	})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	// JSON envelope with ranked open loop citation.
	cardResult, err := client.GetPersonCard(ctx, fmt.Sprintf("person:%d", person.ID), personcard.Options{
		Format:   personcard.FormatJSON,
		MaxItems: 3,
		MaxBytes: personcard.DefaultMaxBytes,
	})
	require.NoError(err)
	assert.Equal("ok", cardResult.Status)
	require.NotNil(cardResult.Card)
	assert.Equal("Alex Example", cardResult.Card.Person.UntrustedText.DisplayName)
	require.NotEmpty(cardResult.Card.Items)
	assert.Equal("open_loop", cardResult.Card.Items[0].Kind)
	assert.Equal(fmt.Sprintf("message:%d", anchor), cardResult.Card.Items[0].Cite.Ref)

	// Markdown format over email reference.
	mdResult, err := client.GetPersonCard(ctx, "email:"+alex, personcard.Options{
		Format: personcard.FormatMarkdown,
	})
	require.NoError(err)
	assert.Equal("ok", mdResult.Status)
	require.NotNil(mdResult.Content)
	assert.Contains(*mdResult.Content, "# Alex Example")
	assert.Contains(*mdResult.Content, fmt.Sprintf("message:%d", anchor))
}
