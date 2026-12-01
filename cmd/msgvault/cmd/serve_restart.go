package cmd

import (
	"fmt"
	"os"
	"strconv"
)

const restartPortEnv = "MSGVAULT_RESTART_API_PORT"

type restartRequest struct {
	executable string
	port       int
}

func (r *restartRequest) Error() string { return "daemon restart requested" }

func (r *restartRequest) env() []string {
	env := os.Environ()
	if r.port != 0 {
		env = append(env, fmt.Sprintf("%s=%d", restartPortEnv, r.port))
	}
	return env
}

func restartPort(configured int) int {
	value := os.Getenv(restartPortEnv)
	_ = os.Unsetenv(restartPortEnv)
	if configured != 0 {
		return configured
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return configured
	}
	return port
}
