//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package docbankmedia

import (
	"fmt"
	"math"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/taskclient"
)

func TestPrivateNetworkMappedIPv4RepresentationProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers[uint32](0, math.MaxUint32))
		ip := net.IPv4(byte(n>>24), byte(n>>16), byte(n>>8), byte(n)).String()
		trust := hegel.Draw(ht, hegel.Booleans())
		endpoints := []string{
			"http://" + ip,
			"http://[::ffff:" + ip + "]",
			fmt.Sprintf("http://[::FFFF:%X:%X]", uint16(n>>16), uint16(n)),
		}
		var wantDocbankAllowed, wantTaskAllowed bool
		var wantTaskKind taskclient.EndpointKind
		for i, endpoint := range endpoints {
			client, clientErr := NewClient(endpoint, nil, WithTrustPrivateNetwork(trust))
			tasks, taskErr := taskclient.New(taskclient.ClientOptions{Endpoint: endpoint, APIKey: "synthetic-key", TrustPrivateNetwork: trust})
			docbankAllowed, taskAllowed := clientErr == nil, taskErr == nil
			assert.Equal(ht, docbankAllowed, taskAllowed, endpoint)
			if i == 0 {
				wantDocbankAllowed, wantTaskAllowed = docbankAllowed, taskAllowed
				if tasks != nil {
					wantTaskKind = tasks.EndpointKind()
				}
			} else {
				assert.Equal(ht, wantDocbankAllowed, docbankAllowed, endpoint)
				assert.Equal(ht, wantTaskAllowed, taskAllowed, endpoint)
			}
			if client != nil {
				assert.Equal(ht, endpoint, client.baseURL)
			}
			if tasks != nil && wantTaskAllowed {
				assert.Equal(ht, wantTaskKind, tasks.EndpointKind(), endpoint)
			}
		}
	})
}

func TestPrivateNetworkZonedLinkLocalProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers[uint64](0, math.MaxUint64))
		trust := hegel.Draw(ht, hegel.Booleans())
		endpoint := fmt.Sprintf("http://[fe80::%x:%x:%x:%x%%25Net%d]:8485/base", uint16(n>>48), uint16(n>>32), uint16(n>>16), uint16(n), n)
		checkPrivateNetworkEndpoint(ht, endpoint, trust, trust)
		if trust {
			client, err := NewClient(endpoint, nil, WithTrustPrivateNetwork(true))
			require.NoError(ht, err)
			assert.Equal(ht, endpoint, client.baseURL)
		}
	})
}
