package api

// CLIRunMessageSendCommand is the owner-only in-process Beeper send. It has no
// legacy flat name, so its wire path is the canonical command path.
const CLIRunMessageSendCommand = "message send"

// IsCLIRunMessageSend reports whether args invoke the in-process message send.
func IsCLIRunMessageSend(args []string) bool {
	return len(args) > 1 && args[0] == "message" && args[1] == "send"
}

// CLIRunCodedError carries a fixed code for the client and the underlying
// cause for the daemon log. Clients only ever see Code.
type CLIRunCodedError struct {
	Code string
	Err  error
}

func (e *CLIRunCodedError) Error() string { return e.Code }

func (e *CLIRunCodedError) Unwrap() error { return e.Err }
