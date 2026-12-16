package importer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOnlyErrorsOf(t *testing.T) {
	assert.False(t, OnlyErrorsOf(nil, context.Canceled))
	assert.True(t, OnlyErrorsOf(errors.Join(context.Canceled, fmt.Errorf("wrapped: %w", context.Canceled)), context.Canceled))
	assert.False(t, OnlyErrorsOf(errors.Join(context.Canceled, errors.New("disk full")), context.Canceled))
}
