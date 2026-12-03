package query

// SetSenderMessageBoundForTest overrides the candidate-path threshold on e.
func (e *SQLiteEngine) SetSenderMessageBoundForTest(bound int) {
	e.senderMessageBound = bound
}
