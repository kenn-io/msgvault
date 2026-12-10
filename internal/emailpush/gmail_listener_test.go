package emailpush

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGmailSubscriber struct {
	validate func(context.Context) error
	pull     func(context.Context) ([]Delivery, error)
	ack      func(context.Context, []string) error
}

func (f *fakeGmailSubscriber) Validate(ctx context.Context) error {
	if f.validate != nil {
		return f.validate(ctx)
	}
	return nil
}

func (f *fakeGmailSubscriber) Pull(ctx context.Context) ([]Delivery, error) {
	if f.pull != nil {
		return f.pull(ctx)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (f *fakeGmailSubscriber) Acknowledge(ctx context.Context, ids []string) error {
	if f.ack != nil {
		return f.ack(ctx, ids)
	}
	return nil
}

func TestGmailListenerStartupValidationAndOrdering(t *testing.T) {
	t.Run("rejects-missing-callbacks-and-bad-bounds-before-setup", func(t *testing.T) {
		require.Error(t, (&GmailListener{}).Run(t.Context()))
		var called atomic.Int32
		l := &GmailListener{
			Subscriber:     &fakeGmailSubscriber{validate: func(context.Context) error { called.Add(1); return nil }},
			ValidateSource: func(context.Context) error { called.Add(1); return nil },
			Watch: func(context.Context) (GmailWatch, error) {
				called.Add(1)
				return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(time.Hour)}, nil
			},
			Wake:     func() error { called.Add(1); return nil },
			RetryMin: -time.Second,
		}
		require.Error(t, l.Run(t.Context()))
		assert.Zero(t, called.Load(), "invalid retry bounds must fail before calling any callback")
	})

	t.Run("setup-order-and-failed-watch-never-wakes", func(t *testing.T) {
		var steps []string
		var wakes atomic.Int32
		l := &GmailListener{
			Subscriber:     &fakeGmailSubscriber{validate: func(context.Context) error { steps = append(steps, "validate"); return nil }},
			ValidateSource: func(context.Context) error { steps = append(steps, "source"); return nil },
			Watch: func(context.Context) (GmailWatch, error) {
				steps = append(steps, "watch")
				return GmailWatch{}, errors.New("watch failed")
			},
			Wake: func() error { wakes.Add(1); return nil },
		}
		require.Error(t, l.Run(t.Context()))
		assert.Equal(t, []string{"source", "validate", "watch"}, steps)
		assert.Zero(t, wakes.Load())
	})
}

func TestGmailListenerACKOnReceiptNumericHistoryAndForeignFilter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var mu sync.Mutex
		var acked [][]string
		var wakes atomic.Int32
		pulls := 0
		l := &GmailListener{
			Subscriber: &fakeGmailSubscriber{
				pull: func(ctx context.Context) ([]Delivery, error) {
					pulls++
					switch pulls {
					case 1:
						// Real Gmail payload: numeric historyId + unknown extra field + Gmail alias.
						raw := `{"emailAddress":"r.e.a.d.e.r@googlemail.com","historyId":123456,"extraField":true}`
						return []Delivery{{AckID: "ack-real", Data: base64.StdEncoding.EncodeToString([]byte(raw))}}, nil
					case 2:
						// Foreign account delivery: ACKed on exclusive subscription without waking.
						raw := `{"emailAddress":"other@example.com","historyId":999}`
						return []Delivery{{AckID: "ack-foreign", Data: base64.StdEncoding.EncodeToString([]byte(raw))}}, nil
					case 3:
						// Empty Pull must not wake.
						return nil, nil
					default:
						cancel()
						return nil, ctx.Err()
					}
				},
				ack: func(_ context.Context, ids []string) error {
					mu.Lock()
					acked = append(acked, append([]string(nil), ids...))
					mu.Unlock()
					return nil
				},
			},
			ValidateSource: func(context.Context) error { return nil },
			Watch: func(context.Context) (GmailWatch, error) {
				return GmailWatch{EmailAddress: "reader@gmail.com", Expiration: time.Now().Add(48 * time.Hour)}, nil
			},
			Wake: func() error { wakes.Add(1); return nil },
		}
		require.ErrorIs(t, l.Run(ctx), context.Canceled)
		// 1 (startup) + 1 (numeric-history alias delivery) = 2; foreign & empty pull do not wake.
		assert.Equal(t, int32(2), wakes.Load())
		assert.Equal(t, [][]string{{"ack-real"}, {"ack-foreign"}}, acked)
	})
}

func TestGmailListenerRecoveryRenewalAndRetirement(t *testing.T) {
	t.Run("pull-error-recovery-requests-catchup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var wakes, pulls atomic.Int32
			l := &GmailListener{
				Subscriber: &fakeGmailSubscriber{
					pull: func(ctx context.Context) ([]Delivery, error) {
						switch pulls.Add(1) {
						case 1:
							return nil, errors.New("transient drop")
						case 2:
							return nil, nil // Recovery triggers catch-up.
						default:
							cancel()
							return nil, ctx.Err()
						}
					},
				},
				ValidateSource: func(context.Context) error { return nil },
				Watch: func(context.Context) (GmailWatch, error) {
					return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(48 * time.Hour)}, nil
				},
				Wake: func() error { wakes.Add(1); return nil },
			}
			require.ErrorIs(t, l.Run(ctx), context.Canceled)
			assert.Equal(t, int32(2), wakes.Load(), "startup + recovery from transient Pull failure")
		})
	})

	t.Run("renewal-wakes-and-identity-change-stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var watches, wakes atomic.Int32
			l := &GmailListener{
				Subscriber:     &fakeGmailSubscriber{},
				ValidateSource: func(context.Context) error { return nil },
				Watch: func(context.Context) (GmailWatch, error) {
					switch watches.Add(1) {
					case 1, 2:
						return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(2 * time.Hour)}, nil
					default:
						return GmailWatch{EmailAddress: "other@example.com", Expiration: time.Now().Add(2 * time.Hour)}, nil
					}
				},
				Wake: func() error { wakes.Add(1); return nil },
			}
			require.ErrorIs(t, l.Run(t.Context()), ErrSourceUnavailable)
			assert.Equal(t, int32(2), wakes.Load())
		})
	})

	t.Run("retired-source-stops-without-acking-or-waking", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var retired atomic.Bool
			var acks, wakes atomic.Int32
			l := &GmailListener{
				Subscriber: &fakeGmailSubscriber{
					pull: func(context.Context) ([]Delivery, error) {
						retired.Store(true)
						return []Delivery{{AckID: "ack-1", Data: ""}}, nil
					},
					ack: func(context.Context, []string) error { acks.Add(1); return nil },
				},
				ValidateSource: func(context.Context) error {
					if retired.Load() {
						return ErrSourceUnavailable
					}
					return nil
				},
				Watch: func(context.Context) (GmailWatch, error) {
					return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(48 * time.Hour)}, nil
				},
				Wake: func() error { wakes.Add(1); return nil },
			}
			require.ErrorIs(t, l.Run(t.Context()), ErrSourceUnavailable)
			assert.Zero(t, acks.Load())
			assert.Equal(t, int32(1), wakes.Load(), "only startup wake before retirement")
		})
	})

	t.Run("renewal-permanent-error-stops-while-transient-retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var watches, wakes atomic.Int32
			permErr := errors.Join(ErrPermanent, errors.New("revoked"))
			l := &GmailListener{
				Subscriber:     &fakeGmailSubscriber{},
				ValidateSource: func(context.Context) error { return nil },
				Watch: func(context.Context) (GmailWatch, error) {
					switch watches.Add(1) {
					case 1:
						return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(2 * time.Hour)}, nil
					case 2:
						return GmailWatch{}, errors.New("transient 503")
					case 3:
						return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(2 * time.Hour)}, nil
					default:
						return GmailWatch{}, permErr
					}
				},
				Wake: func() error { wakes.Add(1); return nil },
			}
			err := l.Run(t.Context())
			require.ErrorIs(t, err, ErrPermanent)
			assert.Equal(t, int32(4), watches.Load(), "transient error retries and succeeds; permanent error stops without retrying")
			assert.Equal(t, int32(2), wakes.Load())
		})
	})

	t.Run("terminal-subscriber-403-stops-without-retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var pulls atomic.Int32
			l := &GmailListener{
				Subscriber: &fakeGmailSubscriber{
					pull: func(context.Context) ([]Delivery, error) {
						pulls.Add(1)
						return nil, &HTTPError{StatusCode: http.StatusForbidden}
					},
				},
				ValidateSource: func(context.Context) error { return nil },
				Watch: func(context.Context) (GmailWatch, error) {
					return GmailWatch{EmailAddress: "reader@example.com", Expiration: time.Now().Add(48 * time.Hour)}, nil
				},
				Wake: func() error { return nil },
			}
			var httpErr *HTTPError
			require.ErrorAs(t, l.Run(t.Context()), &httpErr)
			assert.Equal(t, http.StatusForbidden, httpErr.StatusCode)
			assert.Equal(t, int32(1), pulls.Load())
		})
	})
}
