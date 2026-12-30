package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"golang.org/x/mod/semver"
)

// errDaemonConnectionUnproved means that whatever answers on the port of the
// local daemon could not show that it is the daemon.
var errDaemonConnectionUnproved = errors.New("the process on this port did not prove that it is the msgvault daemon")

// daemonConnectionProofTimeout bounds the proof on a new connection. A busy
// daemon can take a moment to answer.
const daemonConnectionProofTimeout = 5 * time.Second

// provedDaemonHTTPClient returns a client that sends requests only over
// connections on which the daemon has proved its identity. The daemon closes its
// port before it exits, and another user's process can then listen on it. Without
// the proof, that process would receive the API key.
//
// A failed proof looks like a failed dial, because no request was sent. The
// record sources are tried in order, each only if none before it proved the
// connection.
func provedDaemonHTTPClient(sources ...func(context.Context) ([]daemon.RuntimeRecord, error)) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		CheckRedirect: localDaemonHTTPClient.CheckRedirect,
		Transport: &http.Transport{
			MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, address)
				if err != nil {
					return nil, fmt.Errorf("connect to local daemon: %w", err)
				}
				if err := proveDaemonConnection(ctx, conn, address, sources); err != nil {
					_ = conn.Close()
					return nil, &net.OpError{Op: "dial", Net: network, Addr: conn.RemoteAddr(), Err: err}
				}
				return conn, nil
			},
		},
	}
}

// currentDaemonRecords returns the records present at each new connection, so
// that a client keeps working after the daemon restarts on the same port.
// Listing them creates a missing data directory. A connection can still be
// dialing after its command ends, so a client made for one record tries
// onlyDaemonRecord first.
func currentDaemonRecords(dataDir string) func(context.Context) ([]daemon.RuntimeRecord, error) {
	return func(context.Context) ([]daemon.RuntimeRecord, error) {
		current, err := daemonRuntimeStore(dataDir).List()
		if err != nil {
			return nil, fmt.Errorf("list daemon runtimes: %w", err)
		}
		return current, nil
	}
}

func onlyDaemonRecord(rec daemon.RuntimeRecord) func(context.Context) ([]daemon.RuntimeRecord, error) {
	return func(context.Context) ([]daemon.RuntimeRecord, error) { return []daemon.RuntimeRecord{rec}, nil }
}

// predatesDaemonIdentityProof reports whether the record belongs to a daemon from
// before v0.19.0, which cannot prove its identity. Only the record can say so:
// another process on the port could claim the same.
func predatesDaemonIdentityProof(rec daemon.RuntimeRecord) bool {
	version := "v" + strings.TrimPrefix(rec.Version, "v")
	return semver.IsValid(version) && semver.Compare(version, "v0.19.0") < 0
}

// httpClient returns the client for further requests to the selected endpoint.
func (info HTTPStoreInfo) httpClient(cfg *config.Config) *http.Client {
	if info.remoteHTTP != nil {
		return info.remoteHTTP
	}
	if info.Kind != HTTPStoreLocalDaemon || cfg == nil {
		return localDaemonHTTPClient
	}
	return provedDaemonHTTPClient(currentDaemonRecords(cfg.Data.DataDir))
}

func proveDaemonConnection(
	ctx context.Context, conn net.Conn, address string,
	sources []func(context.Context) ([]daemon.RuntimeRecord, error),
) error {
	challenge, err := daemonauth.NewChallenge()
	if err != nil {
		return err
	}
	deadline := time.Now().Add(daemonConnectionProofTimeout)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("limit daemon identity check: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	request := &http.Request{
		Method: http.MethodGet, Host: address, Header: http.Header{},
		URL: &url.URL{Scheme: "http", Host: address, Path: api.DaemonIdentityPath},
	}
	request.Header.Set(api.DaemonIdentityChallengeHeader, challenge)
	if err := request.Write(conn); err != nil {
		return fmt.Errorf("send daemon identity challenge: %w", err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return fmt.Errorf("read daemon identity proof: %w", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent || response.Close || reader.Buffered() != 0 {
		return errDaemonConnectionUnproved
	}
	proof := response.Header.Get(api.DaemonIdentityProofHeader)
	for _, records := range sources {
		known, err := records(ctx)
		if err != nil {
			return fmt.Errorf("read daemon runtime records: %w", err)
		}
		for _, rec := range known {
			if predatesDaemonIdentityProof(rec) {
				// Such a daemon gets its token without a proof, so another process
				// may have it.
				continue
			}
			rt := daemonRuntimeFromRecord(rec)
			if net.JoinHostPort(probeHostForDial(rt.Host), strconv.Itoa(rt.Port)) != address || rec.Metadata == nil {
				continue
			}
			if daemonauth.VerifyProof(rec.Metadata[runtimeShutdownToken], challenge, rec.PID, proof) {
				if !stop() {
					return ctx.Err()
				}
				if err := conn.SetDeadline(time.Time{}); err != nil {
					return fmt.Errorf("release daemon connection: %w", err)
				}
				return nil
			}
		}
	}
	return errDaemonConnectionUnproved
}
