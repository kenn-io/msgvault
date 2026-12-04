package query

// DefaultSenderMessageBoundForTest returns the production candidate-path threshold.
func DefaultSenderMessageBoundForTest() int {
	return senderMessageBound
}

// SetSenderMessageBoundForTest overrides the candidate-path threshold on e.
func (e *SQLiteEngine) SetSenderMessageBoundForTest(bound int) {
	e.senderMessageBoundOverride = bound
}
