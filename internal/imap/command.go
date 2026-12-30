package imap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"go.kenn.io/msgvault/internal/httpretry"
	"golang.org/x/time/rate"
)

var retryHint = regexp.MustCompile(`(?i)\bretry\s+in\s+([0-9]+)\s+seconds?\b`)

// commandRetryDelay accepts server-directed throttling only on a typed NO.
// A bare LIMIT has no delay, so use a one-second fallback.
func commandRetryDelay(err error) (time.Duration, bool) {
	var response *imap.Error
	if !errors.As(err, &response) || response.Type != imap.StatusResponseTypeNo {
		return 0, false
	}
	if match := retryHint.FindStringSubmatch(response.Text); match != nil {
		return httpretry.ParseRetryAfter(match[1], 0, time.Time{})
	}
	if strings.EqualFold(string(response.Code), string(imap.ResponseCodeLimit)) {
		return time.Second, true
	}
	return 0, false
}

// runCommand retries a single read command, never an entire operation with
// cache mutations or writes. Failed attempts' partial results are discarded.
// Each invocation has its own budget; existing transport reconnects may start
// one new invocation on the replacement connection.
func runCommand[T any](ctx context.Context, c *Client, command func() (T, error)) (T, error) {
	var zero T
	result, err := backoff.Retry(ctx, func() (T, error) {
		if err := c.waitCommand(ctx); err != nil {
			return zero, backoff.Permanent(err)
		}
		result, err := command()
		if err == nil {
			return result, nil
		}
		delay, retry := commandRetryDelay(err)
		if !retry {
			return zero, backoff.Permanent(err)
		}
		return zero, backoff.RetryAfter(delay, err)
	}, backoff.WithMaxTries(4), backoff.WithMaxElapsedTime(0), backoff.WithNotify(func(_ error, delay time.Duration) {
		c.logger.Debug("IMAP command limited; waiting to retry", "delay", delay)
	}))
	if err != nil {
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return zero, backoff.AsRetryError(err).LastErr
	}
	return result, nil
}

// WithMaxCommandsPerMinute spaces this client's sync read commands evenly.
// Zero disables pacing. The limiter survives transport reconnects.
func WithMaxCommandsPerMinute(commands int) Option {
	return func(c *Client) {
		if commands > 0 {
			c.commandLimiter = rate.NewLimiter(rate.Limit(float64(commands)/60), 1)
		}
	}
}

// SetCommandClockForTest replaces the clock and sleep used by the command rate
// limiter in tests so pacing can be verified deterministically without real sleeps.
func (c *Client) SetCommandClockForTest(now func() time.Time, sleep func(context.Context, time.Duration) error) {
	c.commandNow = now
	c.commandSleep = sleep
}

func (c *Client) waitCommand(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.commandLimiter == nil {
		return nil
	}
	// Reserve and sleep through injectable seams so tests can verify pacing
	// on a fake clock; with the defaults this matches rate.Limiter.Wait.
	nowFn := c.commandNow
	if nowFn == nil {
		nowFn = time.Now
	}
	sleep := c.commandSleep
	if sleep == nil {
		sleep = sleepContext
	}
	now := nowFn()
	reservation := c.commandLimiter.ReserveN(now, 1)
	if !reservation.OK() {
		return errors.New("wait for IMAP command: rate limit burst exceeded")
	}
	if delay := reservation.DelayFrom(now); delay > 0 {
		if deadline, ok := ctx.Deadline(); ok && now.Add(delay).After(deadline) {
			reservation.CancelAt(now)
			return fmt.Errorf("wait for IMAP command: rate limit delay exceeds %w", context.DeadlineExceeded)
		}
		if err := sleep(ctx, delay); err != nil {
			reservation.CancelAt(nowFn())
			return fmt.Errorf("wait for IMAP command: %w", err)
		}
	}
	return ctx.Err()
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errNoConnection reports a command issued after a failed reconnect left the
// client without a connection. It wraps net.ErrClosed so isNetworkError
// treats it like the dropped connection it follows: callers reconnect or
// skip the mailbox instead of dereferencing a nil client.
var errNoConnection = fmt.Errorf("IMAP connection is not open: %w", net.ErrClosed)

// commandSilence is how long a server may send nothing while a command waits
// for it. A search in a large mailbox can take minutes. A long download is not
// silent, however long it takes.
const commandSilence = 10 * time.Minute

// errServerSilent wraps a timeout so that isNetworkError treats it like a
// dropped connection.
var errServerSilent = fmt.Errorf("IMAP server sent nothing for %s: %w", commandSilence, os.ErrDeadlineExceeded)

// watchCommand runs one command and closes its connection when ctx ends or the
// server goes silent. Nothing else ends the wait for a reply, and a sync that
// waits forever keeps every other scheduled job waiting too. Caller must hold mu.
func watchCommand[T any](ctx context.Context, c *Client, conn *imapclient.Client, command func(*imapclient.Client) (T, error)) (T, error) {
	c.received.Store(time.Now().UnixNano())
	done := make(chan struct{})
	stopped := make(chan error, 1)
	go func() {
		timer := time.NewTimer(commandSilence)
		defer timer.Stop()
		for {
			select {
			case <-done:
				stopped <- nil
				return
			case <-ctx.Done():
				_ = conn.Close()
				stopped <- ctx.Err()
				return
			case <-timer.C:
				silence := time.Since(time.Unix(0, c.received.Load()))
				if silence >= commandSilence {
					_ = conn.Close()
					stopped <- errServerSilent
					return
				}
				timer.Reset(commandSilence - silence)
			}
		}
	}()
	result, err := command(conn)
	close(done)
	if stopErr := <-stopped; stopErr != nil {
		c.invalidateConnLocked(conn)
		var zero T
		return zero, stopErr
	}
	return result, err
}

// connCommand runs command on the current connection through runCommand, or
// fails with errNoConnection when there is none.
func connCommand[T any](ctx context.Context, c *Client, command func(*imapclient.Client) (T, error)) (T, error) {
	if c.conn == nil {
		var zero T
		return zero, errNoConnection
	}
	conn := c.conn
	return runCommand(ctx, c, func() (T, error) { return watchCommand(ctx, c, conn, command) })
}

// connCaps returns the capabilities of the current connection, or none when
// a failed reconnect left the client without one.
func (c *Client) connCaps() imap.CapSet {
	if c.conn == nil {
		return nil
	}
	return c.conn.Caps()
}

func (c *Client) selectCommand(ctx context.Context, mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	// SELECT deselects the old mailbox even when the server rejects the new one.
	c.selectedMailbox = ""
	c.selectedUIDValidity = 0
	c.selectedNumMessages = 0
	c.clearQresyncCapture()
	return connCommand(ctx, c, func(conn *imapclient.Client) (*imap.SelectData, error) { return conn.Select(mailbox, options).Wait() })
}

func (c *Client) listCommand(ctx context.Context, options *imap.ListOptions) ([]*imap.ListData, error) {
	return connCommand(ctx, c, func(conn *imapclient.Client) ([]*imap.ListData, error) { return conn.List("", "*", options).Collect() })
}

func (c *Client) statusCommand(ctx context.Context, mailbox string, options *imap.StatusOptions) (*imap.StatusData, error) {
	return connCommand(ctx, c, func(conn *imapclient.Client) (*imap.StatusData, error) { return conn.Status(mailbox, options).Wait() })
}

func (c *Client) searchCommand(ctx context.Context, criteria *imap.SearchCriteria) (*imap.SearchData, error) {
	return connCommand(ctx, c, func(conn *imapclient.Client) (*imap.SearchData, error) { return conn.UIDSearch(criteria, nil).Wait() })
}

func (c *Client) fetchCommand(ctx context.Context, uids imap.UIDSet, options *imap.FetchOptions) ([]*imapclient.FetchMessageBuffer, error) {
	return connCommand(ctx, c, func(conn *imapclient.Client) ([]*imapclient.FetchMessageBuffer, error) {
		return conn.Fetch(uids, options).Collect()
	})
}

func (c *Client) enableCommand(ctx context.Context) (*imapclient.EnableData, error) {
	return connCommand(ctx, c, func(conn *imapclient.Client) (*imapclient.EnableData, error) {
		return conn.Enable(imap.CapQResync).Wait()
	})
}
