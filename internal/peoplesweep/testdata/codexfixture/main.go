package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
)

var (
	version       = "codex-cli 0.149.0"
	versionBase64 string
	mode          string
	markerBase64  string
	address       string
	secret        string
)

func main() {
	marker, _ := base64.StdEncoding.DecodeString(markerBase64)
	if len(os.Args) > 1 && os.Args[1] == "fixture-descendant" {
		lifeline := connect()
		_, _ = fmt.Println("connected")
		waitForTestEnd(lifeline)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		runVersion(marker)
		return
	}
	if mode == "app-server-descendant" {
		command := exec.Command(os.Args[0], "fixture-descendant")
		command.Stderr = os.Stderr
		_ = command.Run()
		return
	}
	if len(marker) > 0 {
		_ = os.WriteFile(string(marker), []byte("app-server"), 0o600)
	}
}

func runVersion(marker []byte) {
	if encodedVersion, err := base64.StdEncoding.DecodeString(versionBase64); err == nil && len(encodedVersion) > 0 {
		version = string(encodedVersion)
	}
	switch mode {
	case "marker":
		_ = os.WriteFile(string(marker), []byte("version"), 0o600)
	case "hang":
		fmt.Println(secret)
		waitForTestEnd(connect())
	case "descendant":
		// The descendant inherits this process's stdout as its stderr, and
		// reports on its own stdout once it is connected.
		command := exec.Command(os.Args[0], "fixture-descendant")
		command.Stderr = os.Stdout
		connected, err := command.StdoutPipe()
		if err != nil || command.Start() != nil {
			os.Exit(1)
		}
		_, _ = connected.Read(make([]byte, 1))
	}
	fmt.Println(version)
}

// connect opens the connection that shows the test this process is alive.
func connect() net.Conn {
	connection, err := net.Dial("tcp", address)
	if err != nil {
		os.Exit(1)
	}
	return connection
}

// waitForTestEnd blocks until the test closes its end of the connection.
func waitForTestEnd(connection net.Conn) {
	_, _ = io.Copy(io.Discard, connection)
}
