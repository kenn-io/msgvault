package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHexMeetingsDirWindowsDrivePaths(t *testing.T) {
	t.Chdir(t.TempDir())
	current, err := filepath.Abs("not-created")
	require.NoError(t, err)
	drive := filepath.VolumeName(current)
	for _, tc := range []struct{ name, dir, want string }{
		{"drive-relative", drive + "not-created", current},
		{"rooted", `\not-created`, drive + `\not-created`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeMeetingConfig(t, `[[hex]]
account_email = "you@example.com"
meetings_dir = '`+tc.dir+`'
`)
			cfg, err := Load(path, "")
			require.NoError(t, err)
			require.Len(t, cfg.Hex, 1)
			assert.Equal(t, tc.want, cfg.Hex[0].EffectiveMeetingsDir())
		})
	}
}
