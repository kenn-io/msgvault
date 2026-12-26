package scripts

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallPowerShell(t *testing.T) {
	shell := "powershell.exe"
	if runtime.GOOS != "windows" {
		shell = "pwsh"
		if _, err := exec.LookPath(shell); err != nil {
			t.Skip("PowerShell not installed")
		}
	}
	_, err := os.ReadFile("install.ps1") // Track the script in Go's test cache.
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "O'Brien bin")
	require.NoError(t, os.Mkdir(dir, 0o755))
	dest := filepath.Join(dir, "msgvault.exe")
	if runtime.GOOS == "windows" {
		// Keep the installed executable mapped throughout the upgrade.
		data, err := os.ReadFile(os.Getenv("ComSpec"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dest, data, 0o755))
		cmd := exec.CommandContext(ctx, dest, "/d", "/q")
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		require.NoError(t, cmd.Start())
		defer func() {
			_, err := fmt.Fprintln(stdin, "exit 0")
			_ = stdin.Close()
			waitErr := cmd.Wait()
			require.NoError(t, err)
			require.NoError(t, waitErr)
		}()
	} else {
		require.NoError(t, os.WriteFile(dest, []byte("old"), 0o755))
	}

	const install = `
# Use this shell's Archive module even when CI launched Go from PowerShell 7.
$env:PSModulePath = Join-Path $PSHOME 'Modules'
$ErrorActionPreference = 'Continue'
$ProgressPreference = 'Continue'
function Invoke-WebRequest($Uri, $Method, $OutFile, [switch]$UseBasicParsing) {
    if ($ProgressPreference -ne 'SilentlyContinue') { throw 'progress enabled' }
    if ($Method -eq 'Head') {
        return @{StatusCode=200; BaseResponse=@{ResponseUri=[uri]'https://github.com/kenn-io/msgvault/releases/tag/v1.0.0'}}
    }
    $payload = Join-Path $env:TEMP 'payload'
    [IO.Directory]::CreateDirectory($payload) | Out-Null
    Copy-Item -LiteralPath $env:MSGVAULT_TEST_PAYLOAD -Destination (Join-Path $payload 'msgvault.exe')
    # CreateFromDirectory keeps the Unix executable bit; Compress-Archive drops it.
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [IO.Compression.ZipFile]::CreateFromDirectory($payload, $OutFile)
}
if ($PSVersionTable.Platform -eq 'Unix') {
    # Unix can delete a running program, so keep the replaced one as Windows would.
    function Remove-Item {
        [CmdletBinding()]
        param([string]$LiteralPath, [switch]$Recurse, [switch]$Force)
        if ($LiteralPath -like '*.old' -and (Get-Item -LiteralPath $LiteralPath -Force).Length -gt 0) { return }
        Microsoft.PowerShell.Management\Remove-Item @PSBoundParameters
    }
}
Get-Content -Raw ./install.ps1 | Invoke-Expression
if ($ProgressPreference -ne 'Continue' -or $ErrorActionPreference -ne 'Continue') { exit 2 }
`
	// The installer launches the download before installing it, so it must run.
	payload := []byte("#!/bin/sh\nexit 0\n")
	if runtime.GOOS == "windows" {
		payload, err = os.ReadFile(os.Getenv("ComSpec"))
		require.NoError(t, err)
	}
	source := filepath.Join(t.TempDir(), "payload.exe")
	require.NoError(t, os.WriteFile(source, payload, 0o755))
	run := func(dir string) string {
		cmd := exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-Command", install)
		cmd.Env = append(os.Environ(), "TEMP="+t.TempDir(), "MSGVAULT_INSTALL_DIR="+dir, "MSGVAULT_NO_MODIFY_PATH=1", "MSGVAULT_SKIP_CHECKSUM=1",
			"MSGVAULT_TEST_PAYLOAD="+source)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		data, err := os.ReadFile(filepath.Join(dir, "msgvault.exe"))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(payload, data), "installed program differs from the download")
		return string(output)
	}
	manual := filepath.Join(dir, ".msgvault-install-manual.exe.old")
	stale := filepath.Join(dir, ".msgvault-install-01234567-89ab-cdef-0123-456789abcdef.exe.old")
	require.NoError(t, os.WriteFile(manual, nil, 0o600))
	require.NoError(t, os.WriteFile(stale, nil, 0o600))
	upgrade := run(dir)
	assert.FileExists(t, manual)
	assert.NoFileExists(t, stale)
	const tabAdvice = "The web UI's address can change on restart."
	assert.Contains(t, upgrade, "Close and reopen any running msgvault programs")
	assert.Contains(t, upgrade, tabAdvice)
	// An older copy can come first on PATH, so the commands must name the installed one.
	assert.Contains(t, upgrade, `& "FULL_PATH" daemon restart`)
	assert.Contains(t, upgrade, `& "FULL_PATH" daemon status`)
	assert.NotContains(t, upgrade, "msgvault daemon")
	assert.Contains(t, upgrade, `FULL_PATH is the path shown after "Installed" below`)
	assert.Contains(t, upgrade, "Installed "+dest)

	fresh := run(t.TempDir())
	assert.NotContains(t, fresh, "Close and reopen", "fresh install")
	assert.NotContains(t, fresh, tabAdvice)
	assert.Contains(t, fresh, "msgvault database init")
	assert.Contains(t, fresh, "msgvault source gmail add you@gmail.com")
}
