package cmd

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
)

func TestRegisterLoopAgendaJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    config.TaskIntegrationConfig
		origin string
		want   bool
	}{
		{"disabled", config.TaskIntegrationConfig{}, "http://127.0.0.1:8080", false},
		{"default off", config.TaskIntegrationConfig{Enabled: true}, "http://127.0.0.1:8080", false},
		{"opted in", config.TaskIntegrationConfig{Enabled: true, AutoAgenda: true}, "http://127.0.0.1:8080", true},
		{"opted in without an origin", config.TaskIntegrationConfig{Enabled: true, AutoAgenda: true}, "", false},
		{"opted in without kata", config.TaskIntegrationConfig{AutoAgenda: true}, "http://127.0.0.1:8080", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sched := scheduler.New(nil)
			require.NoError(t, registerLoopAgendaJob(sched, tc.cfg, nil, tc.origin))
			assert.Equal(t, tc.want, sched.IsJobScheduled("loops-agenda"))
		})
	}
}

func TestLoopAgendaOrigin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		publicURL string
		apiPort   int
		addr      net.Addr
		want      string
	}{
		{"loopback", "", 8080, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}, "http://127.0.0.1:8080"},
		{"named address", "", 8080, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 8080}, "http://192.0.2.10:8080"},
		{"ipv6", "", 8080, &net.TCPAddr{IP: net.IPv6loopback, Port: 8080}, "http://[::1]:8080"},
		{"every ipv4 interface", "", 8080, &net.TCPAddr{IP: net.IPv4zero, Port: 8080}, ""},
		{"every ipv6 interface", "", 8080, &net.TCPAddr{IP: net.IPv6unspecified, Port: 8080}, ""},
		{"random port without public url", "", 0, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}, ""},
		{"random port with public url", "https://archive.example.test", 0, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 54321}, "https://archive.example.test"},
		{"public url on every interface", "https://archive.example.test/", 8080, &net.TCPAddr{IP: net.IPv4zero, Port: 8080}, "https://archive.example.test"},
		{"public url over a named address", "https://archive.example.test", 8080, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 8080}, "https://archive.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, loopAgendaOrigin(tc.publicURL, tc.apiPort, tc.addr))
		})
	}
}
