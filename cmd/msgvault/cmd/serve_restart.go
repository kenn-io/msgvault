package cmd

import "path/filepath"

const restartPortEnv = "MSGVAULT_RESTART_PORT"

func restartPortPath(dataDir string) string { return filepath.Join(dataDir, "serve.restart-port") }

type restartError struct {
	port int
}

func (r *restartError) Error() string { return "daemon restart requested" }
