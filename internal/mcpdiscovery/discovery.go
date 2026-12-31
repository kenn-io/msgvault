// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import "go.kenn.io/kit/agentmcp"

func store(directory string) agentmcp.ListenerStore {
	return agentmcp.ListenerStore{Dir: directory, Service: "msgvault-mcp"}
}

type Endpoint = agentmcp.Listener

// Publish runs only after bind succeeds. The caller removes discovery state
// after the listener closes, including shutdown caused by a serving error.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	return store(directory).Publish(address, token, backendURL)
}

// UpdateBackendURL refreshes this process's published listener after daemon recovery.
func UpdateBackendURL(directory, backendURL string) error {
	return store(directory).UpdateBackendURL(backendURL)
}

func List(directory string) ([]Endpoint, error) {
	return store(directory).List()
}
