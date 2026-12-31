// Package searchhttp configures connections to online search providers.
package searchhttp

import (
	"net/http"

	"go.kenn.io/kit/httptransport"
)

// NewTransport probes idle HTTP/2 connections so searches recover after sleep.
func NewTransport() http.RoundTripper {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	clone := transport.Clone()
	httptransport.ConfigureHTTP2HealthCheck(clone)
	return clone
}
