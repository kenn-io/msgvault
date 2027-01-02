package vcard

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResourceOwnershipMatchesDuplicateOccurrences(t *testing.T) {
	const prefix = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Person\r\n"
	const notes = "NOTE:Same\r\nNOTE:Same\r\n"
	const suffix = "END:VCARD\r\n"
	prepared, err := ParseResourceEnvelope([]byte(prefix + notes + suffix))
	require.NoError(t, err)
	for _, occurrence := range prepared.PropertyTree {
		if occurrence.Property.Name == "NOTE" {
			prepared.NativeMappings = append(prepared.NativeMappings, NativeMapping{Identity: occurrence.Identity, Table: "person_attribute_values", RowID: int64(occurrence.Identity.Ordinal), Field: "value", Kind: HandlingDerived})
		}
	}
	// Mapping storage order must not change which duplicate owns each row.
	prepared.NativeMappings[0], prepared.NativeMappings[1] = prepared.NativeMappings[1], prepared.NativeMappings[0]
	for _, tc := range []struct {
		name     string
		body     string
		mismatch bool
	}{
		{"identical", prefix + notes + suffix, false},
		{"server property", prefix + "PRODID:Server\r\n" + notes + suffix, false},
		{"extra duplicate", prefix + notes + "NOTE:Same\r\n" + suffix, true},
		{"missing duplicate", prefix + "NOTE:Same\r\n" + suffix, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			canonical, err := ParseResourceEnvelope([]byte(tc.body))
			require.NoError(err)
			rebound, err := RebindResourceOwnership(prepared, canonical, true)
			if tc.mismatch {
				require.ErrorIs(err, ErrResourceOwnershipMismatch)
				return
			}
			require.NoError(err)
			require.Len(rebound.NativeMappings, 2)
			shift := 0
			if strings.Contains(tc.body, "PRODID:") {
				shift = 1
			}
			for i, mapping := range rebound.NativeMappings {
				assert.Equal(prepared.NativeMappings[i].RowID, mapping.RowID)
				assert.Equal(prepared.NativeMappings[i].Identity.Ordinal+shift, mapping.Identity.Ordinal)
			}
			for _, residue := range rebound.Residue {
				assert.NotEqual("NOTE", residue.Property.Name)
			}
		})
	}
}

func TestResourceOwnershipPreservesForeignMappingAndLeavesChangedValuesAsResidue(t *testing.T) {
	prepared, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Person\r\nNOTE:Original\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	prepared.SourceRef = "carddav:1"
	for _, occurrence := range prepared.PropertyTree {
		if occurrence.Property.Name == "NOTE" {
			prepared.NativeMappings = []NativeMapping{{Identity: occurrence.Identity, SourceRef: "retained-source", Table: "person_attribute_values", RowID: 7, Field: "value", Kind: HandlingDerived}}
		}
	}
	for _, text := range []string{"Original", "Remote change"} {
		t.Run(text, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			incoming, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Person\r\nNOTE:" + text + "\r\nEND:VCARD\r\n"))
			require.NoError(err)
			incoming.SourceRef = prepared.SourceRef
			rebound, err := RebindResourceOwnership(prepared, incoming, false)
			require.NoError(err)
			assert.Equal(incoming.StoredBody, rebound.StoredBody)
			if text == "Original" {
				require.Len(rebound.NativeMappings, 1)
				assert.Equal("retained-source", rebound.NativeMappings[0].SourceRef)
			} else {
				assert.Empty(rebound.NativeMappings)
				noteResidue := false
				for _, occurrence := range rebound.Residue {
					if occurrence.Property.Name == "NOTE" {
						noteResidue = true
					}
				}
				assert.True(noteResidue)
			}
		})
	}
}

func TestResourceOwnershipPhoneCanonicalizationRejectsLossyChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		version  string
		local    string
		remote   string
		wantPass bool
	}{
		{
			name:     "cosmetic formatting accepted",
			local:    "TEL:+1 (202) 555-0100",
			remote:   "TEL:+12025550100",
			wantPass: true,
		},
		{
			name:     "dialing pause removal rejected",
			local:    `TEL;VALUE=text:1800556\,\,123`,
			remote:   "TEL:1800556123",
			wantPass: false,
		},
		{
			name:     "invented country code rejected",
			local:    "TEL:2025550100",
			remote:   "TEL:+12025550100",
			wantPass: false,
		},
		{
			name:     "reordered vCard 3.0 dialing waits rejected",
			version:  "3.0",
			local:    "TEL:+12025550100;12;34",
			remote:   "TEL:+12025550100;34;12",
			wantPass: false,
		},
		{
			name:     "non-tel SIP URI punctuation change rejected",
			local:    "TEL;VALUE=uri:sip:pbx-east.example.com",
			remote:   "TEL;VALUE=uri:sip:pbxeast.example.com",
			wantPass: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			version := tc.version
			if version == "" {
				version = "4.0"
			}
			prepared, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:" + version + "\r\nUID:p\r\nFN:Person\r\n" + tc.local + "\r\nEND:VCARD\r\n"))
			require.NoError(t, err)
			for _, occ := range prepared.PropertyTree {
				if occ.Property.Name == "TEL" {
					prepared.NativeMappings = []NativeMapping{{
						Identity: occ.Identity, Table: "person_contact_points", RowID: 1, Field: "original_value", Kind: HandlingNative,
					}}
				}
			}
			canonical, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:" + version + "\r\nUID:p\r\nFN:Person\r\n" + tc.remote + "\r\nEND:VCARD\r\n"))
			require.NoError(t, err)
			_, err = RebindResourceOwnership(prepared, canonical, true)
			if tc.wantPass {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrResourceOwnershipMismatch)
			}
		})
	}
}

func TestStructuredNameMatchesFullNameAndEmailValueType(t *testing.T) {
	t.Parallel()
	assert.True(t, StructuredNameMatchesFullName(Version30, Property{Name: "N", RawValue: "Example;Alice;;;"}, "Alice Example"))
	assert.False(t, StructuredNameMatchesFullName(Version30, Property{Name: "N", RawValue: ";;;;"}, "Alice Example"))
	assert.False(t, StructuredNameMatchesFullName(Version30, Property{Name: "N", RawValue: "Example;Alice;;;;Different;Jr"}, "Alice Example"))

	prepared, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p\r\nFN:Alice Example\r\nN:;Alice Example;;;\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	for i := range prepared.PropertyTree {
		if prepared.PropertyTree[i].Property.Name == "N" {
			prepared.PropertyTree[i].GeneratedName = true
		}
	}
	splitRemote, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p\r\nFN:Alice Example\r\nN;CHARSET=UTF-8:Example;Alice;;;\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	rebound, err := RebindResourceOwnership(prepared, splitRemote, true)
	require.NoError(t, err)
	foundGenerated := false
	for _, occ := range rebound.PropertyTree {
		if occ.Property.Name == "N" {
			foundGenerated = occ.GeneratedName
		}
	}
	assert.True(t, foundGenerated, "split generated N on write confirmation must keep GeneratedName ownership")

	emailPrep, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Alice\r\nEMAIL:alice@example.test\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	for _, occ := range emailPrep.PropertyTree {
		if occ.Property.Name == "EMAIL" {
			emailPrep.NativeMappings = []NativeMapping{{
				Identity: occ.Identity, Table: "person_contact_points", RowID: 1, Field: "original_value", Kind: HandlingNative,
			}}
		}
	}
	binaryRemote, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Alice\r\nEMAIL;VALUE=binary:alice@example.test\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	_, err = RebindResourceOwnership(emailPrep, binaryRemote, true)
	require.ErrorIs(t, err, ErrResourceOwnershipMismatch)

	// Server-added mailto: prefix on a text EMAIL must be rejected (only case folding is canonical).
	mailtoRemote, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Alice\r\nEMAIL:mailto:alice@example.test\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	_, err = RebindResourceOwnership(emailPrep, mailtoRemote, true)
	require.ErrorIs(t, err, ErrResourceOwnershipMismatch)

	// A revision-only refresh (matchCanonicalContacts=false) after server-split N
	// must retain GeneratedName ownership until FN or N actually changes.
	refreshed, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p\r\nREV:20260102T000000Z\r\nFN:Alice Example\r\nN;CHARSET=UTF-8:Example;Alice;;;\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	afterRefresh, err := RebindResourceOwnershipWithOptions(rebound, refreshed, false, false)
	require.NoError(t, err)
	keptAfterRefresh := false
	for _, occ := range afterRefresh.PropertyTree {
		if occ.Property.Name == "N" {
			keptAfterRefresh = occ.GeneratedName
		}
	}
	assert.True(t, keptAfterRefresh, "revision-only refresh must preserve GeneratedName on server-split N")

	// When the server changes N or FN on refresh, ownership drops to the provider.
	editedNRemote, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p\r\nFN:Alice Example\r\nN:Smith;Alice;;;\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	afterEditedN, err := RebindResourceOwnershipWithOptions(rebound, editedNRemote, false, false)
	require.NoError(t, err)
	for _, occ := range afterEditedN.PropertyTree {
		if occ.Property.Name == "N" {
			assert.False(t, occ.GeneratedName, "provider-edited N must drop GeneratedName ownership")
		}
	}

	// vCard 4.0 server-added matching N when none was sent claims GeneratedName,
	// while a pre-existing provider-owned N does not.
	v4NoN, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Alice Example\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	v4WithN, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Alice Example\r\nN:Example;Alice;;;\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	v4Rebound, err := RebindResourceOwnership(v4NoN, v4WithN, true)
	require.NoError(t, err)
	v4Generated := false
	for _, occ := range v4Rebound.PropertyTree {
		if occ.Property.Name == "N" {
			v4Generated = occ.GeneratedName
		}
	}
	assert.True(t, v4Generated, "vCard 4.0 server-synthesized N must be marked GeneratedName")

	providerOwned, err := RebindResourceOwnership(v4WithN, v4WithN, true)
	require.NoError(t, err)
	for _, occ := range providerOwned.PropertyTree {
		if occ.Property.Name == "N" {
			assert.False(t, occ.GeneratedName, "provider-owned N sent by caller must remain non-generated")
		}
	}

	// Generated FN (unnamed contact) accepts matching server-synthesized N.
	unnamedPrep, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Unnamed Contact\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	for i := range unnamedPrep.PropertyTree {
		if unnamedPrep.PropertyTree[i].Property.Name == "FN" {
			unnamedPrep.PropertyTree[i].GeneratedFullName = true
		}
	}
	outgoingHash, err := unnamedPrep.CardDAVSemanticHash()
	require.NoError(t, err)
	unnamedBody := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:p\r\nFN:Unnamed Contact\r\nN:Contact;Unnamed;;;\r\nEND:VCARD\r\n")
	assert.True(t, unnamedPrep.MatchesCardDAVWriteConfirmation(unnamedBody, outgoingHash),
		"generated FN must match server-synthesized N on write confirmation")

	// Unnamed vCard 3.0 contact with GeneratedFullName + empty GeneratedName (N:;;;;)
	// must keep GeneratedName ownership across confirmation so renaming fills in N.
	unnamedV3, err := ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p\r\nEMAIL:alice@example.test\r\nEND:VCARD\r\n"))
	require.NoError(t, err)
	unnamedV3.RenderMetadata.RenderRequired = true
	unnamedV3, err = unnamedV3.PrepareWireRender(Version30)
	require.NoError(t, err)
	require.Contains(t, string(unnamedV3.StoredBody), "\r\nN:;;;;\r\n")
	unnamedV3Canon, err := ParseResourceEnvelope(unnamedV3.StoredBody)
	require.NoError(t, err)
	unnamedV3Rebound, err := RebindResourceOwnership(unnamedV3, unnamedV3Canon, true)
	require.NoError(t, err)
	v3EmptyGenerated := false
	for _, occ := range unnamedV3Rebound.PropertyTree {
		if occ.Property.Name == "N" {
			v3EmptyGenerated = occ.GeneratedName
		}
	}
	assert.True(t, v3EmptyGenerated, "unnamed vCard 3.0 N:;;;; must retain GeneratedName ownership")

	// Server-split GeneratedName survives an unrelated EMAIL edit and drops on FN rename.
	emailProp, err := NewProperty("", "EMAIL", "alice@example.test")
	require.NoError(t, err)
	withEmail, err := rebound.MergeProperties([]PropertyEdit{{Property: emailProp}})
	require.NoError(t, err)
	renderedEmailEdit, err := withEmail.RenderView(Version30)
	require.NoError(t, err)
	assert.Contains(t, string(renderedEmailEdit), "N:Example;Alice;;;")

	v4WithEmail, err := v4Rebound.MergeProperties([]PropertyEdit{{Property: emailProp}})
	require.NoError(t, err)
	renderedV4EmailEdit, err := v4WithEmail.RenderView(Version40)
	require.NoError(t, err)
	assert.Contains(t, string(renderedV4EmailEdit), "N:Example;Alice;;;")
}
