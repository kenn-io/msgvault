package directorytest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonContactPointsCurrentAndHistoricalValues(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	ctx := t.Context()
	personID := storetest.NewPerson(t, st)

	inputs := []store.PersonContactPointInput{
		{AddressKind: store.ContactAddressPhone, ServiceSlug: new("whatsapp"),
			OriginalValue: "+1 (202) 555-0123",
			Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser, Pref: new(1)}},
		{AddressKind: store.ContactAddressEmail, OriginalValue: "Alice@Example.com",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}},
		{AddressKind: store.ContactAddressUsername, ServiceSlug: new("slack"),
			ScopeKind: new("workspace"), ScopeValue: new("T0EXAMPLE"),
			OriginalValue: "Alice",
			Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}},
	}
	created := make([]store.PersonContactPoint, 0, len(inputs))
	for _, input := range inputs {
		point, err := st.AddPersonContactPointContext(ctx, personID, input)
		require.NoError(err)
		created = append(created, *point)
	}
	assert.Equal(new("WhatsApp"), created[0].ServiceLabel)
	assert.Nil(created[1].ServiceLabel)
	assert.Equal("+12025550123", created[0].NormalizedValue)
	assert.Equal("alice@example.com", created[1].NormalizedValue)
	assert.Equal("alice", created[2].NormalizedValue)
	require.NoError(st.SupersedePersonContactPointContext(ctx, personID, created[0].Envelope.ID, nil))
	current, err := st.ListPersonContactPointsContext(ctx, personID, true)
	require.NoError(err)
	assert.Len(current, 2)
	all, err := st.ListPersonContactPointsContext(ctx, personID, false)
	require.NoError(err)
	assert.Len(all, 3)
}

func TestSameUsernameIsSafeAcrossServicesAndScopes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	ctx := t.Context()
	personID := storetest.NewPerson(t, st)

	for _, scope := range []string{"irc.example.net", "irc.example.org"} {
		_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressUsername, ServiceSlug: new("irc"),
			ScopeKind: new("network"), ScopeValue: new(scope), OriginalValue: "alice",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
	}
	points, err := st.ListPersonContactPointsContext(ctx, personID, true)
	require.NoError(err)
	require.Len(points, 2)
	assert.ElementsMatch([]string{"irc.example.net", "irc.example.org"},
		[]string{*points[0].ScopeValue, *points[1].ScopeValue})
}

func TestContactPointScopeKindAndLanguageValidation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	ctx := t.Context()
	personID := storetest.NewPerson(t, st)

	_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("slack"),
		OriginalValue: "alice", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.ErrorIs(err, store.ErrServiceScopeRequired)
	_, err = st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: "pager", OriginalValue: "12345",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.ErrorIs(err, store.ErrInvalidContactAddressKind)
	point, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressLanguage, OriginalValue: "en-GB",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceVCardImport,
			VCard: store.VCardIdentity{Property: "LANGUAGE"}},
	})
	require.NoError(err)
	assert.Equal("en-gb", point.NormalizedValue)
	assert.Equal("en-GB", point.OriginalValue)
}

func TestRetractedContactPointLeavesCurrentSetButStaysInHistory(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := storetest.New(t).Store
	ctx := t.Context()
	personID := storetest.NewPerson(t, st)
	_, err := st.AddPersonContactPointContext(ctx, personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("x"),
		OriginalValue: "@alice",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceExtraction, Confidence: new(0.6)},
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, "UPDATE person_contact_points SET superseded_at = CURRENT_TIMESTAMP")
	require.NoError(err)
	current, err := st.ListPersonContactPointsContext(ctx, personID, true)
	require.NoError(err)
	assert.Empty(current)
	all, err := st.ListPersonContactPointsContext(ctx, personID, false)
	require.NoError(err)
	require.Len(all, 1)
	assert.Nil(all[0].Envelope.ActiveUntil)
	assert.NotNil(all[0].Envelope.SupersededAt)
}

func TestPublishSavedPhoneText(t *testing.T) {
	t.Parallel()
	point := store.PersonContactPoint{AddressKind: store.ContactAddressPhone, OriginalValue: "020 7946 0018", URI: new("tel:wrong number")}
	assert.Equal(t, point.OriginalValue, point.VCardValue())
}

func TestPublishLegacyEscapedPhone(t *testing.T) {
	t.Parallel()
	point := store.PersonContactPoint{AddressKind: store.ContactAddressPhone, OriginalValue: `1800556\,\,123`}
	projection, ok := point.VCardProjection()
	require.True(t, ok)
	assert.Equal(t, `1800556\,\,123`, projection.Value)
}

func TestAddPersonContactPointRejectsMismatchedURI(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	st := storetest.New(t).Store
	person := storetest.MustPromotedPerson(ctx, t, st, "uri-check@example.test", "Alex")

	for _, tc := range []struct {
		name string
		in   store.PersonContactPointInput
		ok   bool
	}{
		{
			name: "mismatched phone tel URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550999",
				URI: new("tel:+12025550111"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "matching phone tel URI with extension accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+1 (202) 555-0111",
				URI: new("tel:+12025550111;ext=5"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "mismatched URL URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "https://new.example.test",
				URI: new("https://old.example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "mismatched IMPP URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "xmpp:new@example.test",
				URI: new("xmpp:old@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "matching URL URI accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "https://new.example.test",
				URI: new("HTTPS://new.example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "phone dialing pause mismatch rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "1800556,,123",
				URI: new("tel:1800556123"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "phone invented US country code rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "2025550100",
				URI: new("tel:+12025550100"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "mismatched email mailto URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "new@example.test",
				URI: new("mailto:old@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "matching email mailto URI accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "match@example.test",
				URI: new("MAILTO:Match@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "mismatched username URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressUsername, OriginalValue: "xmpp:new@example.test",
				URI: new("xmpp:old@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "bare email override URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "new@example.test",
				URI: new("old@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "mismatched social profile URL rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressSocial, OriginalValue: "https://social.example/new",
				URI: new("https://social.example/old"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "plain IMPP address with mismatched xmpp URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "new@example.test",
				URI: new("xmpp:old@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "plain IMPP address with matching xmpp URI accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "match@example.test",
				URI: new("xmpp:match@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "plain IMPP xmpp resource case mismatch rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "alice@example.test/Desktop",
				URI: new("xmpp:alice@example.test/desktop"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "plain IMPP xmpp bare JID case difference with matching resource accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "Alice@Example.test/Desktop",
				URI: new("xmpp:alice@example.test/Desktop"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "plain web link with mismatched URL URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "new.example.test/profile",
				URI: new("https://old.example.test/profile"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "plain web link with matching URL URI accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "Match.Example.Test/Profiles/Alice",
				URI: new("https://match.example.test/Profiles/Alice"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "plain web link with different URL path case rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "match.example.test/Profiles/Alice",
				URI: new("https://match.example.test/profiles/alice"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "full URL differing only in hostname case accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "https://Example.COM/Profiles/Alice",
				URI: new("https://example.com/Profiles/Alice"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "URL non-root trailing slash difference rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "example.test/docs",
				URI: new("https://example.test/docs/"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "URL query trailing slash difference rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "https://example.test/?x=1",
				URI: new("https://example.test/?x=1/"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "phone matching subscriber with bare semicolon pause accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550100",
				URI: new("tel:+12025550100;123"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "phone conflicting bare semicolon pause rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550100;123",
				URI: new("tel:+12025550100;999"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "phone matching bare semicolon pause accepted",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+1 202 555 0100;123",
				URI: new("tel:+12025550100;123"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "email mailto URI with query parameters rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
				URI: new("mailto:alice@example.test?cc=other@example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "email mailto URI with percent-encoded address rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
				URI: new("mailto:alice%40example.test"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "plain IMPP with unrelated hierarchical URL rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressIMPP, OriginalValue: "alice@example.test",
				URI: new("https://stale.example.test/other"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
		{
			name: "host and port web link matches https URI",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "example.test:8443/profile",
				URI: new("https://example.test:8443/profile"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
			ok: true,
		},
		{
			name: "host and port web link with mismatched URI rejected",
			in: store.PersonContactPointInput{
				AddressKind: store.ContactAddressURL, OriginalValue: "example.test:8443/profile",
				URI: new("https://other.example.test:8443/profile"), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.AddPersonContactPointContext(ctx, person.ID, tc.in)
			if tc.ok {
				require.NoError(err)
			} else {
				require.ErrorIs(err, store.ErrContactPointURIMismatch)
				assert.NotContains(t, err.Error(), tc.in.OriginalValue)
				if tc.in.URI != nil {
					assert.NotContains(t, err.Error(), *tc.in.URI)
				}
			}
		})
	}
}

func TestContactPointExportIgnoresPreExistingMismatchedURI(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	phone := store.PersonContactPoint{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550999",
		URI: new("tel:+12025550111"),
	}
	assert.Equal("+12025550999", phone.VCardValue())
	phoneProj, ok := phone.VCardProjection()
	require.True(ok)
	assert.Equal("TEL", phoneProj.Property)
	assert.Equal("+12025550999", phoneProj.Value)
	assert.Nil(phoneProj.ValueType, "ignored stale tel: URI must not emit VALUE=uri")

	webLink := store.PersonContactPoint{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://new.example.test",
		URI: new("https://old.example.test"),
	}
	assert.Equal("https://new.example.test", webLink.VCardValue())

	impp := store.PersonContactPoint{
		AddressKind: store.ContactAddressIMPP, OriginalValue: "xmpp:new@example.test",
		URI: new("xmpp:old@example.test"),
	}
	assert.Equal("xmpp:new@example.test", impp.VCardValue())

	email := store.PersonContactPoint{
		AddressKind: store.ContactAddressEmail, OriginalValue: "new@example.test",
		URI: new("mailto:old@example.test"),
	}
	assert.Equal("new@example.test", email.VCardValue())

	username := store.PersonContactPoint{
		AddressKind: store.ContactAddressUsername, OriginalValue: "xmpp:new@example.test",
		URI: new("xmpp:old@example.test"),
	}
	assert.Equal("xmpp:new@example.test", username.VCardValue())

	bareEmail := store.PersonContactPoint{
		AddressKind: store.ContactAddressEmail, OriginalValue: "new@example.test",
		URI: new("old@example.test"),
	}
	assert.Equal("new@example.test", bareEmail.VCardValue())

	socialURL := store.PersonContactPoint{
		AddressKind: store.ContactAddressSocial, OriginalValue: "https://social.example/new",
		URI: new("https://social.example/old"),
	}
	assert.Equal("https://social.example/new", socialURL.VCardValue())

	plainIMPP := store.PersonContactPoint{
		AddressKind: store.ContactAddressIMPP, OriginalValue: "new@example.test",
		URI: new("xmpp:old@example.test"),
	}
	assert.Empty(plainIMPP.VCardValue(), "plain IMPP with mismatched URI must not export the stale URI")

	plainWeb := store.PersonContactPoint{
		AddressKind: store.ContactAddressURL, OriginalValue: "new.example.test/profile",
		URI: new("https://old.example.test/profile"),
	}
	assert.Empty(plainWeb.VCardValue(), "plain web link with mismatched URI must not export the stale URL")

	spacedPhoneExt := store.PersonContactPoint{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550111",
		URI: new("tel:+1 202 555 0111;ext=5"),
	}
	assert.Equal("tel:+1 202 555 0111;ext=5", spacedPhoneExt.VCardValue(),
		"cosmetically spaced tel: URI with extension must preserve the extension on export")

	importedPausePhone := store.PersonContactPoint{
		AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550100",
		URI: new("tel:+12025550100;123"),
	}
	assert.Equal("tel:+12025550100;123", importedPausePhone.VCardValue(),
		"imported tel: URI with bare dialing pause must preserve the pause on export")

	hostPortLink := store.PersonContactPoint{
		AddressKind: store.ContactAddressURL, OriginalValue: "example.test:8443/profile",
		URI: new("https://example.test:8443/profile"),
	}
	assert.Equal("https://example.test:8443/profile", hostPortLink.VCardValue(),
		"bare host:port link must preserve its https URI on export")

	hostPortMismatched := store.PersonContactPoint{
		AddressKind: store.ContactAddressURL, OriginalValue: "example.test:8443/profile",
		URI: new("https://stale.example.test:8443/profile"),
	}
	assert.Empty(hostPortMismatched.VCardValue(),
		"bare host:port link with mismatched URI must not export a scheme-less URL")
}
