package apitest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store"
)

const OperationArchiveUID = "1234567890abcdef1234567890abcdef"

type OperationKeyring struct{}

var operationTestTokenKey = store.OperationTokenKey{
	KeyID: strings.Repeat("1", 32), KeyBytes: bytes.Repeat([]byte{0x42}, 32),
	State: store.OperationTokenKeyActive,
}

func (OperationKeyring) ActiveOperationTokenKey(context.Context) (store.OperationTokenKey, error) {
	return operationTestTokenKey, nil
}

func (OperationKeyring) OperationTokenKey(context.Context, string) (store.OperationTokenKey, error) {
	return operationTestTokenKey, nil
}

func MustOperationIntID(t *testing.T, kind operations.Kind, value int64) operations.StableID {
	t.Helper()
	id, err := operations.NewInt64ID(kind, value)
	require.NoError(t, err)
	return id
}
