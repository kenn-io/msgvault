package textutil

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFoldAccents(t *testing.T) {
	for input, want := range map[string]string{"ABC": "abc", "École": "ecole", "Núñez": "nunez", "Zoë": "zoe", "Noe\u0301": "noe", "İ": "i", "李Zoëパ김": "李zoeパ김", "ハ\u309a": "ハ\u309a"} {
		assert.Equal(t, want, FoldAccents(input), input)
	}
}
