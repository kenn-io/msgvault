// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"path/filepath"

	"go.kenn.io/kit/agentmcp"
)

func store(directory string) agentmcp.ListenerStore {
	if abs, err := filepath.Abs(directory); err == nil {
		directory = abs
	}
	return agentmcp.ListenerStore{Dir: directory, Service: "msgvault-mcp"}
}

// Endpoint describes an existing listener. TokenPath locates a private file;
// status output never includes the bearer token itself.
type Endpoint struct {
	PID          int    `json:"pid"`
	PIDUnchecked bool   `json:"pid_unchecked,omitzero"`
	Transport    string `json:"transport"`
	URL          string `json:"url"`
	BackendURL   string `json:"backend_url,omitempty"`
	TokenPath    string `json:"token_path,omitempty"`
}

// Publish runs only after bind succeeds. The caller removes discovery state
// after the listener closes, including shutdown caused by a serving error.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	return store(directory).Publish(address, token, backendURL)
}

// UpdateBackendURL refreshes this process's published listener after daemon recovery.
func UpdateBackendURL(directory, backendURL string) error {
	return store(directory).UpdateBackendURL(backendURL)
}

// List exposes the PID check in status JSON, where kit omits it.
func List(directory string) ([]Endpoint, error) {
	listeners, err := store(directory).List()
	if err != nil {
		return nil, err
	}
	endpoints := make([]Endpoint, len(listeners))
	for i, listener := range listeners {
		endpoints[i] = Endpoint{
			PID: listener.PID, PIDUnchecked: listener.PIDUnchecked,
			Transport: listener.Transport, URL: listener.URL,
			BackendURL: listener.BackendURL, TokenPath: listener.TokenPath,
		}
	}
	return endpoints, nil
}
