package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBackupScannerAppliesWorkingDirectory(t *testing.T) {
	cwd := t.TempDir()

	cmd, err := newBackupScanner(t.Context(), []string{"--repo", "fixture"}, cwd)

	require.NoError(t, err, "newBackupScanner")
	assert.Equal(t, cwd, cmd.Dir, "working directory")
	assert.Equal(t, []string{"--no-log-file", "backup", "create", "--repo", "fixture"}, cmd.Args[1:])
}

func TestStreamBackupPipeValidUTF8Chunks(t *testing.T) {
	for _, tc := range []struct {
		value   string
		oneByte bool
	}{
		{"é", true}, {"界", true}, {"😀", true},
		{strings.Repeat("x", 32767) + "😀" + strings.Repeat("y", 32768) + "é界😀", false},
	} {
		t.Run(fmt.Sprintf("%q", tc.value[:min(len(tc.value), 8)]), func(t *testing.T) {
			var got strings.Builder
			reader := io.Reader(strings.NewReader(tc.value))
			if tc.oneByte {
				reader = iotest.OneByteReader(reader)
			}
			err := streamBackupPipe(reader, cliStreamStdout, func(label, data string) error {
				assert.Equal(t, cliStreamStdout, label)
				assert.NotEmpty(t, data)
				assert.True(t, utf8.ValidString(data), "chunk must be valid UTF-8: %q", data)
				assert.LessOrEqual(t, len(data), 32*1024)
				got.WriteString(data)
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.value, got.String())
		})
	}
}

func TestStreamBackupPipeTerminalAndMalformedBytes(t *testing.T) {
	readErr := errors.New("synthetic read failure")
	for _, tc := range []struct {
		name   string
		reader io.Reader
		want   string
		err    error
	}{
		{"data with EOF", iotest.DataErrReader(strings.NewReader("é")), "é", nil},
		{"data with error", iotest.DataErrReader(io.MultiReader(strings.NewReader("界"), iotest.ErrReader(readErr))), "界", readErr},
		{"held suffix then EOF", bytes.NewReader([]byte("prefix\xe2\x82")), "prefix\uFFFD", nil},
		{"held suffix then error", io.MultiReader(bytes.NewReader([]byte("prefix\xf0\x9f")), iotest.ErrReader(readErr)), "prefix", readErr},
		{"malformed bytes", io.MultiReader(bytes.NewReader([]byte("\xe0\x80")), bytes.NewReader([]byte("\x80\xe2")), bytes.NewReader([]byte("a\xff"))), "\uFFFD\uFFFD\uFFFD\uFFFDa\uFFFD", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bytes.Buffer
			err := streamBackupPipe(tc.reader, cliStreamStdout, func(_ string, data string) error { _, _ = got.WriteString(data); return nil })
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.want, got.String())
		})
	}
}

func TestStreamBackupPipeDrainsAfterEmitFailure(t *testing.T) {
	emitErr, readErr := errors.New("emit failure"), errors.New("read failure")
	r1, r2, r3 := bytes.NewReader([]byte("first")), bytes.NewReader([]byte("second")), bytes.NewReader([]byte("third"))
	reader := io.MultiReader(r1, r2, r3, iotest.ErrReader(readErr))
	calls := 0
	err := streamBackupPipe(reader, cliStreamStderr, func(label, _ string) error {
		assert.Equal(t, cliStreamStderr, label)
		calls++
		return emitErr
	})
	require.ErrorIs(t, err, emitErr)
	assert.Equal(t, 1, calls)
	assert.Zero(t, r1.Len())
	assert.Zero(t, r2.Len())
	assert.Zero(t, r3.Len())
}
