package cmd

const restartPortEnv = "MSGVAULT_RESTART_PORT"

type restartError struct {
	port int
}

func (r *restartError) Error() string { return "daemon restart requested" }
