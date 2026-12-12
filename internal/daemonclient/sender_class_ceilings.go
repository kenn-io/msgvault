package daemonclient

import (
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
)

func senderCeilingFromGenerated[C, B ~string](ceiling *C, basis *B) store.SenderCeilingReadout {
	if ceiling == nil || basis == nil {
		return store.SenderCeilingReadout{}
	}
	result := store.SenderCeiling(senderclass.Relationship(*ceiling))
	if result.SenderClassCeilingBasis != senderclass.Basis(*basis) {
		return store.SenderCeilingReadout{}
	}
	return result
}
