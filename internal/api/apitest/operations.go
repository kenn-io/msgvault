package apitest

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store/operationlog"
)

const OperationArchiveUID = "1234567890abcdef1234567890abcdef"

type OperationKeyring struct{}

var operationTestTokenKey = operationlog.OperationTokenKey{
	KeyID: strings.Repeat("1", 32), KeyBytes: bytes.Repeat([]byte{0x42}, 32),
	State: operationlog.OperationTokenKeyActive,
}

func (OperationKeyring) ActiveOperationTokenKey(context.Context) (operationlog.OperationTokenKey, error) {
	return operationTestTokenKey, nil
}

func (OperationKeyring) OperationTokenKey(context.Context, string) (operationlog.OperationTokenKey, error) {
	return operationTestTokenKey, nil
}

func MustOperationIntID(t *testing.T, kind operations.Kind, value int64) operations.StableID {
	t.Helper()
	id, err := operations.NewInt64ID(kind, value)
	require.NoError(t, err)
	return id
}
