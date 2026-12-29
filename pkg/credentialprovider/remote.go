package credentialprovider

import (
	"context"
	"encoding/json/v2"
	"slices"
	"sync"
	"time"
)

// RemoteSource supplies credentials for one configured HTTP endpoint. Unlike
// a delegated exchange, the helper owns renewal and needs no request journal.
type RemoteSource struct {
	fetch func(context.Context) ([]byte, error)

	mu      sync.Mutex
	held    *heldCredential
	refresh *remoteRefresh
}

type remoteRefresh struct {
	done chan struct{}
	err  error
}

// RemoteToken identifies one issuance, even when a helper returns the same
// bearer string twice. Pass it to Invalidate if the server returns HTTP 401.
type RemoteToken struct {
	Bearer string
	lease  *heldCredential
}

// NewRemoteSource prepares a version 1 request for a trusted local helper.
// The caller must send the resulting bearer only to the configured endpoint.
func NewRemoteSource(argv []string, endpoint string) (*RemoteSource, error) {
	data, err := json.Marshal(struct {
		Version  int    `json:"version"`
		Endpoint string `json:"endpoint"`
	}{1, endpoint})
	if err != nil || endpoint == "" || !validCommand(argv) || len(data) > MaxDocumentBytes {
		return nil, ErrInvalidRequest
	}
	argv = slices.Clone(argv)
	return &RemoteSource{fetch: func(ctx context.Context) ([]byte, error) {
		return exchange(ctx, argv, data)
	}}, nil
}

// Token shares a refresh (including its error) with concurrent callers.
// A caller can stop waiting without canceling another caller's exchange.
func (s *RemoteSource) Token(ctx context.Context) (RemoteToken, error) {
	for {
		if err := ctx.Err(); err != nil {
			return RemoteToken{}, err
		}
		s.mu.Lock()
		if s.held.valid(time.Now()) {
			token := RemoteToken{Bearer: s.held.bearer, lease: s.held}
			s.mu.Unlock()
			return token, nil
		}
		pending := s.refresh
		if pending == nil {
			pending = &remoteRefresh{done: make(chan struct{})}
			s.refresh = pending
			// Other callers may still need the token after this request
			// ends. The helper exchange enforces its own AttemptTimeout.
			go s.runRefresh(context.WithoutCancel(ctx), pending)
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return RemoteToken{}, ctx.Err()
		case <-pending.done:
			if pending.err != nil {
				return RemoteToken{}, pending.err
			}
		}
	}
}

func (s *RemoteSource) runRefresh(ctx context.Context, pending *remoteRefresh) {
	held, err := s.obtain(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.refresh = held, nil
	pending.err = err
	close(pending.done)
}

// Invalidate retires only the rejected lease. The next request obtains a new one.
func (s *RemoteSource) Invalidate(rejected RemoteToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held == rejected.lease {
		s.held = nil
	}
}

func (s *RemoteSource) obtain(ctx context.Context) (*heldCredential, error) {
	started := time.Now()
	data, err := s.fetch(ctx)
	if err != nil {
		return nil, err
	}
	var response struct {
		Version   int        `json:"version"`
		Token     string     `json:"token"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if _, ok := decodeDocument(data, &response); !ok || response.Version != 1 || !bearerToken.MatchString(response.Token) {
		return nil, ErrInvalidResponse
	}
	held := &heldCredential{bearer: response.Token}
	if response.ExpiresAt != nil {
		lifetime := response.ExpiresAt.Sub(started)
		held.started = started
		held.usable = lifetime - min(lifetime/2, renewMargin)
		if !held.valid(time.Now()) {
			return nil, ErrCredentialExpired
		}
	}
	return held, nil
}
