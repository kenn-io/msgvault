package daemonclient

import "go.kenn.io/msgvault/internal/senderclass"

// senderClassFromGenerated leaves the readout empty when an older daemon
// omits the class, so callers do not mistake missing evidence for a class.
func senderClassFromGenerated[C, B, R ~string](class *C, basis *B, relationship *R) senderclass.Readout {
	if class == nil || basis == nil {
		return senderclass.Readout{}
	}
	readout := senderclass.Readout{SenderClass: senderclass.Class(*class), SenderClassBasis: senderclass.Basis(*basis)}
	if relationship != nil {
		readout.SenderRelationship = senderclass.Relationship(*relationship)
	}
	return readout
}
