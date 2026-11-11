package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func remoteSchemaStub(t *testing.T, health func(w http.ResponseWriter)) (*atomic.Int32, context.Context) {
	t.Helper()
	var healthRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			healthRequests.Add(1)
			health(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"persons": []any{}})
	}))
	t.Cleanup(server.Close)
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
	})
	remoteAPISchemaCheckEnabled = true
	t.Cleanup(func() { remoteAPISchemaCheckEnabled = false })
	return &healthRequests, testCtx
}

func TestOpenRemoteStoreVerifiesAPISchemaOnMatchingMajor(t *testing.T) {
	require := require.New(t)
	healthRequests, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "api_schema_version": api.APISchemaVersion,
		})
	})

	client, info, err := OpenHTTPStore(testCtx)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	assert.Equal(t, HTTPStoreConfiguredRemote, info.Kind)
	assert.Equal(t, int32(1), healthRequests.Load())
}

func TestOpenRemoteStoreRejectsAPISchemaMajorMismatch(t *testing.T) {
	require := require.New(t)
	_, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "api_schema_version": "1.44.0",
		})
	})

	_, _, err := OpenHTTPStore(testCtx)
	require.ErrorContains(err, `daemon API schema version "1.44.0" is incompatible`)
}

func TestOpenRemoteStoreRejectsPreviousMajorSchema(t *testing.T) {
	require := require.New(t)
	_, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "api_schema_version": "2.35.0",
		})
	})

	client, _, err := OpenHTTPStore(testCtx)
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	require.ErrorContains(err, `daemon API schema version "2.35.0" is incompatible`)
}

func TestOpenRemoteStoreRejectsPreUnknownDirectionSchema(t *testing.T) {
	_, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"5.0.0"}`))
	})
	client, _, err := OpenHTTPStore(testCtx)
	if client != nil {
		t.Cleanup(func() { _ = client.Close() })
	}
	require.ErrorContains(t, err, `daemon API schema version "5.0.0" is incompatible`)
}

// newerMinorAPISchemaVersion returns the next minor version after this CLI's.
func newerMinorAPISchemaVersion(t *testing.T) string {
	t.Helper()
	parts := strings.Split(api.APISchemaVersion, ".")
	require.Len(t, parts, 3)
	minor, err := strconv.Atoi(parts[1])
	require.NoError(t, err)
	return fmt.Sprintf("%s.%d.0", parts[0], minor+1)
}

func TestOpenRemoteStoreSchemaMinorVersions(t *testing.T) {
	for _, tc := range []struct {
		name, version, wantErr string
	}{
		{name: "same", version: api.APISchemaVersion},
		{name: "newer minor", version: newerMinorAPISchemaVersion(t)},
		{name: "older minor", version: "5.1.0", wantErr: `daemon API schema version "5.1.0" is older than this CLI's`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			healthRequests, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "ok", "api_schema_version": tc.version,
				})
			})

			client, _, err := OpenHTTPStore(testCtx)
			if client != nil {
				t.Cleanup(func() { _ = client.Close() })
			}
			assert.Equal(t, int32(1), healthRequests.Load())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestOpenRemoteStoreRejectsDaemonWithoutSchemaVersion(t *testing.T) {
	require := require.New(t)
	_, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	})

	_, _, err := OpenHTTPStore(testCtx)
	require.ErrorContains(err, "does not report an API schema version")
	require.ErrorContains(err, "upgrade the daemon")
}

func TestIdentityCommandsRejectIncompatibleDaemonBeforeReadingOrWriting(t *testing.T) {
	for _, command := range []struct {
		name string
		run  func(context.Context, *testing.T) (string, error)
	}{
		{"list", func(ctx context.Context, t *testing.T) (string, error) {
			t.Helper()
			return runIdentityMatchesCLI(ctx, t, "", "list")
		}},
		{"accept", func(ctx context.Context, t *testing.T) (string, error) {
			t.Helper()
			return runIdentityMatchesCLI(ctx, t, "", "accept", "17", "--review-token", "review-token-17")
		}},
		{"reject", func(ctx context.Context, t *testing.T) (string, error) {
			t.Helper()
			return runIdentityMatchesCLI(ctx, t, "", "reject", "17", "--review-token", "review-token-17")
		}},
		{"scoring", func(ctx context.Context, t *testing.T) (string, error) {
			t.Helper()
			return runPersonScoringCLI(ctx, t, "status")
		}},
	} {
		t.Run(command.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var operationRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/health" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"2.35.0"}`))
					return
				}
				operationRequests.Add(1)
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			ctx := withStoreResolverConfig(t, &config.Config{
				Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true},
			})
			remoteAPISchemaCheckEnabled = true
			t.Cleanup(func() { remoteAPISchemaCheckEnabled = false })
			_, err := command.run(ctx, t)
			require.ErrorContains(err, "incompatible")
			assert.Zero(operationRequests.Load())
		})
	}
}

func TestOpenRemoteStoreSurfacesHealthProbeFailure(t *testing.T) {
	require := require.New(t)
	_, testCtx := remoteSchemaStub(t, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	_, _, err := OpenHTTPStore(testCtx)
	require.ErrorContains(err, "verify remote daemon API schema version")
}

func TestDaemonRuntimeCompatibilityRejectsLegacyRecordWithoutSchemaVersion(t *testing.T) {
	require := require.New(t)

	current := &DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: api.APISchemaVersion}
	require.NoError(daemonRuntimeCompatibilityError(current))

	legacy := &DaemonRuntime{API: daemonAPIVersion}
	err := daemonRuntimeCompatibilityError(legacy)
	require.ErrorContains(err, "does not report an API schema version")
	require.ErrorContains(err, "upgrade the daemon")

	previousMajor := &DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: "4.1.0"}
	require.ErrorContains(daemonRuntimeCompatibilityError(previousMajor),
		`daemon API schema version "4.1.0" is incompatible`)
	require.ErrorContains(daemonRuntimeCompatibilityError(&DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: "5.0.0"}),
		`daemon API schema version "5.0.0" is incompatible`)

	olderMinor := &DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: "5.1.0"}
	require.ErrorContains(daemonRuntimeCompatibilityError(olderMinor),
		`daemon API schema version "5.1.0" is older than this CLI's`)

	newerMinor := &DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: newerMinorAPISchemaVersion(t)}
	require.NoError(daemonRuntimeCompatibilityError(newerMinor))

	previousSchema := &DaemonRuntime{API: daemonAPIVersion, APISchemaVersion: "2.35.0"}
	require.ErrorContains(daemonRuntimeCompatibilityError(previousSchema),
		`daemon API schema version "2.35.0" is incompatible`)
}

// agentDelegatedSchemaStub sets up a stub HTTP server that serves the health
// endpoint for openAgentDelegatedStore, enables the schema check, and restores
// state on cleanup.
func agentDelegatedSchemaStub(t *testing.T, sessionResponse string, health func(w http.ResponseWriter)) (*atomic.Int32, context.Context) {
	t.Helper()
	var healthRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			healthRequests.Add(1)
			health(w)
			return
		}
		if r.URL.Path == "/api/session" && sessionResponse != "" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sessionResponse))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	// Write a token file with a fake secret.
	tokenFile, err := os.CreateTemp(t.TempDir(), "agent-token-*")
	require.NoError(t, err)
	_, _ = tokenFile.WriteString("mva1_fakesecretfortesting")
	_ = tokenFile.Close()
	ctx := testInvocationContext(t.Context(), config.NewDefaultConfig(), invocationOptions{
		agentURL:           server.URL,
		agentTokenFile:     tokenFile.Name(),
		agentAllowInsecure: true,
		agentURLChanged:    true,
		agentTokenChanged:  true,
	})

	remoteAPISchemaCheckEnabled = true
	t.Cleanup(func() { remoteAPISchemaCheckEnabled = false })
	return &healthRequests, ctx
}

// TestOpenAgentDelegatedStoreRejectsMismatchedSchema verifies that
// openAgentDelegatedStore rejects a daemon with an incompatible API schema.
func TestOpenAgentDelegatedStoreRejectsMismatchedSchema(t *testing.T) {
	require := require.New(t)
	_, ctx := agentDelegatedSchemaStub(t, "", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "api_schema_version": "1.0.0",
		})
	})

	_, _, err := openAgentDelegatedStore(ctx, invocationFromContext(ctx))
	require.ErrorContains(err, "incompatible")
}

func TestOpenAgentDelegatedStoreReportsAuthenticationFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	_, ctx := agentDelegatedSchemaStub(t, "", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Invalid or missing API key"}`))
	})

	_, _, err := openAgentDelegatedStore(ctx, invocationFromContext(ctx))
	require.ErrorContains(err, "agent authentication failed: token is invalid, expired, revoked, or agent access is disabled")
	assert.NotContains(err.Error(), "schema version")
	var apiErr *daemonclient.APIError
	require.ErrorAs(err, &apiErr)
	assert.Equal(http.StatusUnauthorized, apiErr.Status)
}

func TestOpenAgentDelegatedStoreRequiresDelegatedAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name, session string
		delegated     bool
	}{
		{"pre-delegation keyless daemon", `{"auth_mode":"loopback"}`, false},
		{"owner API key", `{"auth_mode":"api_key"}`, false},
		{"owner session", `{"auth_mode":"session"}`, false},
		{"unauthenticated", `{"auth_mode":"required"}`, false},
		{"missing auth mode", `{}`, false},
		{"missing session endpoint", "", false},
		{"delegated token", `{"auth_mode":"delegated"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			healthRequests, ctx := agentDelegatedSchemaStub(t, tc.session, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "ok", "api_schema_version": api.APISchemaVersion,
				})
			})

			client, info, err := OpenHTTPStore(ctx)
			if client != nil {
				t.Cleanup(func() { _ = client.Close() })
			}
			if tc.delegated {
				require.NoError(err)
				assert.Equal(HTTPStoreAgentDelegated, info.Kind)
				assert.Equal(int32(1), healthRequests.Load(), "one authenticated health probe")
				return
			}
			require.ErrorContains(err, "verify agent authentication")
			assert.Nil(client, "no client may be returned without delegated authentication")
		})
	}
}
