package textfold

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFoldApostrophes(t *testing.T) {
	t.Parallel()

	for _, variant := range []string{
		"O'Neil",
		"O\u2019Neil",
		"O\u2018Neil",
		"O\u02bcNeil",
		"O\uff07Neil",
	} {
		assert.Equal(t, "o'neil", Fold(variant), variant)
	}
	assert.Equal(t, "pat's cafe", Fold("Pat\u2019s Caf\u00e9"))
	assert.Equal(t, "отчет", Fold("ОТЧЁТ"))
}
