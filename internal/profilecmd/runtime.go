// Package profilecmd builds commands for working with individual people.
package profilecmd

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
)

const (
	flagJSON    = "json"
	personValue = "person"
)

// Runtime connects profile commands to the CLI's daemon selection and diagnostics.
type Runtime struct {
	Open       func(context.Context) (*daemonclient.Client, error)
	UsageError func(*cobra.Command, error) error
}

// PositiveID validates a numeric argument before the command contacts the daemon.
func (r Runtime) PositiveID(cmd *cobra.Command, raw, kind string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, r.UsageError(cmd, fmt.Errorf("%s ID must be a positive integer", kind))
	}
	return id, nil
}
