package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEndpointOriginIgnoresOnlyTheDefaultPort(t *testing.T) {
	t.Parallel()
	for _, same := range [][2]string{
		{"https://embed.example.com/v1", "https://embed.example.com:443/v2"},
		{"http://[fe80::1%25en0]/v1", "http://[fe80::1%25en0]:80/v1"},
	} {
		assert.Equal(t, EndpointOrigin(same[0]), EndpointOrigin(same[1]))
	}
	for _, other := range [][2]string{
		{"https://embed.example.com/v1", "https://embed.example.com:80/v1"},
		{"http://[fe80::1%25en0]/v1", "http://[fe80::1:80%25en0]/v1"},
		{"http://[fe80::1%25en0]/v1", "http://[fe80::1%25EN0]/v1"},
	} {
		assert.NotEqual(t, EndpointOrigin(other[0]), EndpointOrigin(other[1]))
	}
}
