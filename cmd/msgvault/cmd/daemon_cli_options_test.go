package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/clirun"
)

// A new root flag must be either forwarded to the daemon or refused by it.
func TestDaemonRunnerClassifiesEveryRootFlag(t *testing.T) {
	root := &cobra.Command{Use: "msgvault"}
	registerRootFlags(root)
	root.PersistentFlags().VisitAll(func(flag *pflag.Flag) {
		refused := clirun.DaemonFlagIn([]string{"gc", "--" + flag.Name + "=x"}) != ""
		assert.NotEqual(t, clirun.IsLoggingFlag(flag.Name), refused, "--%s", flag.Name)
	})
}

func TestVerifySubprocessReadsAddressAsText(t *testing.T) {
	assert.Equal(t, []string{"verify", "--json", "--", "--config=/tmp/other.toml"},
		cliVerifySubprocessArgs(api.CLIVerifyRequest{Email: "--config=/tmp/other.toml", SampleSize: 100, JSON: true}))
}
