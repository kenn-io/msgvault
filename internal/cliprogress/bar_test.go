package cliprogress

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestFormatCLIProgressBar(t *testing.T) {
	tests := []struct {
		name  string
		pct   float64
		style BarStyle
		want  string
	}{
		{
			name:  "default half",
			pct:   50,
			style: BarStyle{Width: 30, Filled: "=", Empty: " "},
			want:  "[===============               ]",
		},
		{
			name:  "custom style",
			pct:   50,
			style: BarStyle{Width: 10, Filled: "#", Empty: "-"},
			want:  "[#####-----]",
		},
		{
			name:  "clamps high",
			pct:   125,
			style: BarStyle{Width: 4, Filled: "=", Empty: " "},
			want:  "[====]",
		},
		{
			name:  "clamps low",
			pct:   -10,
			style: BarStyle{Width: 4, Filled: "=", Empty: " "},
			want:  "[    ]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, FormatBar(tt.pct, tt.style))
		})
	}
}

func TestWriteCLIProgressPercent(t *testing.T) {
	var buf bytes.Buffer

	WritePercent(&buf, 2, 4)

	assert.Equal(t, "\r  [===============               ]  50%", buf.String())
}

func TestWriteCLIProgressPercentIgnoresUnknownTotal(t *testing.T) {
	var buf bytes.Buffer

	WritePercent(&buf, 2, 0)

	assert.Empty(t, buf.String())
}

func TestFormatCLIProgressDuration(t *testing.T) {
	tests := []struct {
		name  string
		d     time.Duration
		style DurationStyle
		want  string
	}{
		{
			name:  "spaced seconds",
			d:     45 * time.Second,
			style: DurationSpaced,
			want:  "45s",
		},
		{
			name:  "spaced minutes",
			d:     65 * time.Second,
			style: DurationSpaced,
			want:  "1m 5s",
		},
		{
			name:  "spaced hours",
			d:     2*time.Hour + 3*time.Minute + 4*time.Second,
			style: DurationSpaced,
			want:  "2h 3m",
		},
		{
			name:  "compact minutes",
			d:     65 * time.Second,
			style: DurationCompactMinutes,
			want:  "1m05s",
		},
		{
			name:  "compact long minutes",
			d:     2*time.Hour + 3*time.Minute + 4*time.Second,
			style: DurationCompactMinutes,
			want:  "123m04s",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, FormatDuration(tt.d, tt.style))
		})
	}
}

func TestFormatSize(t *testing.T) {
	assert.Equal(t, "3.2G", FormatSize(3435973837))
	assert.Equal(t, "2.0T", FormatSize(2<<40))
	assert.Equal(t, "1.0M", FormatSize(1<<20-1))
	assert.Equal(t, "1.0G", FormatSize(1<<30-1))
	assert.Equal(t, "1.0T", FormatSize(1<<40-1))
}
