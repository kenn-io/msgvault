// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"fmt"

	"go.kenn.io/kit/agentmcp"
)

func store(directory string) agentmcp.ListenerStore {
	return agentmcp.ListenerStore{Dir: directory, Service: "msgvault-mcp"}
}

type Endpoint = agentmcp.Listener

// Publish runs only after bind succeeds. The caller removes discovery state
// after the listener closes, including shutdown caused by a serving error.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	cleanup, err := store(directory).Publish(address, token, backendURL)
	if err != nil {
		return nil, fmt.Errorf("publish MCP listener: %w", err)
	}
	return cleanup, nil
}

// UpdateBackendURL refreshes this process's published listener after daemon recovery.
func UpdateBackendURL(directory, backendURL string) error {
	if err := store(directory).UpdateBackendURL(backendURL); err != nil {
		return fmt.Errorf("update MCP listener backend URL: %w", err)
	}
	return nil
}

func List(directory string) ([]Endpoint, error) {
	listeners, err := store(directory).List()
	if err != nil {
		return nil, fmt.Errorf("list MCP listeners: %w", err)
	}
	return listeners, nil
}
