package senderclass

// EvidenceUnavailable marks a read that could not establish complete identity
// or relationship evidence. It must not be reported as an unrelated sender.
const EvidenceUnavailable Basis = "evidence_unavailable"

// Readout separates a message's authentication-gated class from its exact
// address relationship. An omitted relationship means evidence is unavailable;
// none means the lookup completed and found no qualifying relationship.
// These fields establish neither authorship nor permission to act on content.
type Readout struct {
	SenderClass        Class        `json:"sender_class,omitempty" enum:"unverified,verified,known,contact,self" doc:"Authentication-gated sender identity class, derived at read time."`
	SenderClassBasis   Basis        `json:"sender_class_basis,omitempty" enum:"source_owned,auth_failed,no_auth_evidence,curated_person,owner_sent_to,dmarc_pass,platform,invalid_relationship,evidence_unavailable" doc:"Why sender_class was returned."`
	SenderRelationship Relationship `json:"sender_relationship,omitempty" enum:"contact,known,none" doc:"Exact-mailbox relationship to the archive owner, independent of authentication. Omitted when evidence is unavailable."`
}

// UnavailableReadout reports a read that could not complete its evidence lookup.
func UnavailableReadout() Readout {
	return Readout{SenderClass: Unverified, SenderClassBasis: EvidenceUnavailable}
}

// ReadoutFor classifies a sender from source-native ownership, the receiver's
// authentication state, and a completed relationship lookup.
func ReadoutFor(sourceIsFromMe bool, auth AuthState, relationship Relationship) Readout {
	result := Classify(Evidence{SourceIsFromMe: sourceIsFromMe, Auth: auth, Relationship: relationship})
	readout := Readout{SenderClass: result.Class, SenderClassBasis: result.Basis}
	if !sourceIsFromMe {
		readout.SenderRelationship = relationship
	}
	return readout
}
