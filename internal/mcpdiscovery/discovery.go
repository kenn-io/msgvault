// Package mcpdiscovery publishes the local HTTP MCP listener for CLI clients.
package mcpdiscovery

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

const service = "msgvault-mcp"

// Endpoint describes an existing listener. TokenPath locates a private file;
// status output never includes the bearer token itself.
type Endpoint struct {
	PID        int    `json:"pid"`
	Transport  string `json:"transport"`
	URL        string `json:"url"`
	BackendURL string `json:"backend_url,omitempty"`
	TokenPath  string `json:"token_path,omitempty"`
}

// Publish runs only after bind succeeds. The caller removes discovery state
// after the listener closes, including shutdown caused by a serving error.
func Publish(directory, address, token, backendURL string) (func() error, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("MCP discovery: %w", err)
	}
	store := daemon.RuntimeStore{Dir: directory, Prefix: "mcp"}
	endpoint := daemon.Endpoint{Network: daemon.NetworkTCP, Address: address}
	// A client may send a wildcard address such as 0.0.0.0 to its HTTP proxy.
	baseURL, err := endpoint.LocalBaseURL()
	if err != nil {
		return nil, fmt.Errorf("MCP discovery: %w", err)
	}
	rec := daemon.NewRuntimeRecord(service, "", endpoint)
	rec.Metadata = map[string]string{"url": baseURL + "/mcp", "backend_url": backendURL}
	tokenPath := ""
	if token != "" {
		file, err := os.CreateTemp(directory, "mcp-token-*")
		if err != nil {
			return nil, fmt.Errorf("MCP discovery: %w", err)
		}
		tokenPath = file.Name()
		_, writeErr := file.WriteString(token)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			_ = os.Remove(tokenPath)
			return nil, fmt.Errorf("MCP discovery: %w", err)
		}
		rec.Metadata["token_path"] = tokenPath
	}
	recordPath, err := store.Write(rec)
	if err != nil {
		if tokenPath != "" {
			_ = os.Remove(tokenPath)
		}
		return nil, fmt.Errorf("MCP discovery: %w", err)
	}
	return func() error {
		recordErr := os.Remove(recordPath)
		var tokenErr error
		if tokenPath != "" {
			tokenErr = os.Remove(tokenPath)
		}
		return errors.Join(recordErr, tokenErr)
	}, nil
}

// UpdateBackendURL refreshes this process's published listener after daemon
// recovery. Stdio servers have no listener record to update.
func UpdateBackendURL(directory, backendURL string) error {
	store := daemon.RuntimeStore{Dir: directory, Prefix: "mcp"}
	path, err := store.Path(os.Getpid())
	if err != nil {
		return fmt.Errorf("MCP discovery: %w", err)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("MCP discovery: %w", err)
	}
	rec, err := store.Read(path)
	if err != nil {
		return fmt.Errorf("MCP discovery: %w", err)
	}
	rec.Metadata["backend_url"] = backendURL
	if _, err := store.Write(rec); err != nil {
		return fmt.Errorf("MCP discovery: %w", err)
	}
	return nil
}

// List is observational: it never starts a daemon or prunes another process's
// records. Only records matching the live process's creation identity are
// returned, so PID reuse after an unclean exit cannot revive stale records.
func List(directory string) ([]Endpoint, error) {
	endpoints := []Endpoint{}
	if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
		return endpoints, nil
	} else if err != nil {
		return nil, fmt.Errorf("MCP discovery: %w", err)
	}
	if err := safefileio.ValidatePrivateDir(directory); err != nil {
		return nil, fmt.Errorf("MCP discovery: %w", err)
	}
	records, err := (daemon.RuntimeStore{Dir: filepath.Clean(directory), Prefix: "mcp"}).List()
	if err != nil {
		return nil, fmt.Errorf("read MCP listener status: %w", err)
	}
	for _, rec := range records {
		if rec.Service != service || !daemon.ProcessAlive(rec.PID) {
			continue
		}
		if daemon.CompareRuntimeProcessIdentity(rec) != daemon.ProcessIdentityMatch {
			continue
		}
		endpoints = append(endpoints, Endpoint{PID: rec.PID, Transport: "http", URL: rec.Metadata["url"], BackendURL: rec.Metadata["backend_url"], TokenPath: rec.Metadata["token_path"]})
	}
	return endpoints, nil
}
