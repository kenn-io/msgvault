package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportICSCommandRequiresIdentifier(t *testing.T) {
	root := newRootCommand()
	root.AddCommand(newImportICSCommand(forwardImport))
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs([]string{"--home", t.TempDir(), "--no-log-file", "import-ics", "example.ics"})
	err := executeRootContext(t.Context(), root)
	require.ErrorContains(t, err, "--identifier is required")
	assert.Equal(t, 2, ExitCode(err))
	assert.Contains(t, output.String(), "hint:")
}

func TestImportICSCommandImportsFile(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	f := newDaemonImportFixture(t)
	path := filepath.Join(t.TempDir(), "example.ics")
	raw := []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:command@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:Example command event\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	requirements.NoError(os.WriteFile(path, raw, 0600))
	stdout, _, err := f.run(t.Context(), "import-ics", "--identifier=example-export", path)
	requirements.NoError(err)
	assertions.Contains(stdout, "Events: 1 updated, 0 not updated\n")
	stdout, _, err = f.run(t.Context(), "import-ics", "--identifier=example-export", path)
	requirements.NoError(err)
	assertions.Contains(stdout, "Events: 0 updated, 1 not updated\n")
	st := f.store
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), "ics", "example-export")
	requirements.NoError(err)
	invalid := filepath.Join(t.TempDir(), "invalid.ics")
	requirements.NoError(os.WriteFile(invalid, []byte("invalid calendar"), 0600))
	_, _, err = f.run(t.Context(), "import-ics", "--identifier=invalid-export", invalid)
	requirements.Error(err)
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), "ics", "invalid-export")
	requirements.ErrorIs(err, store.ErrSourceNotFound)
	oversized := filepath.Join(t.TempDir(), "oversized.ics")
	large := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:large@example.com\r\nDTSTART:20270302T120000Z\r\nDESCRIPTION:" + strings.Repeat("x", 64<<20) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	requirements.NoError(os.WriteFile(oversized, []byte(large), 0600))
	_, _, err = f.run(t.Context(), "import-ics", "--identifier=oversized-export", oversized)
	requirements.Error(err)
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), "ics", "oversized-export")
	requirements.ErrorIs(err, store.ErrSourceNotFound)

	mixed := filepath.Join(t.TempDir(), "mixed.ics")
	mixedRaw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:good@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:Good event\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nDTSTART:20270303T120000Z\r\nSUMMARY:Broken event\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	requirements.NoError(os.WriteFile(mixed, []byte(mixedRaw), 0600))
	stdout, _, err = f.run(t.Context(), "import-ics", "--identifier=mixed-export", mixed)
	requirements.NoError(err)
	assertions.Contains(stdout, "Events: 1 updated, 0 not updated, 1 skipped\n")
	assertions.Contains(stdout, `skipped event 2 ("Broken event"): event has no UID`)
}
