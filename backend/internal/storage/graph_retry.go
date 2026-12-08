package storage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"
)

const (
	defaultGraphMaxRetries   = 5
	defaultGraphBaseBackoff  = 500 * time.Millisecond
	defaultGraphMaxBackoff   = 30 * time.Second
	defaultGraphMaxTotalWait = 60 * time.Second
)

// graphRetryConfig controls how Microsoft Graph throttling responses (429/503)
// are retried across all Graph-backed providers.
type graphRetryConfig struct {
	maxRetries   int
	baseBackoff  time.Duration
	maxBackoff   time.Duration
	maxTotalWait time.Duration
	now          func() time.Time
	jitter       func(time.Duration) time.Duration
	sleep        func(context.Context, time.Duration) error
}

func defaultGraphRetryConfig() graphRetryConfig {
	return graphRetryConfig{
		maxRetries:   defaultGraphMaxRetries,
		baseBackoff:  defaultGraphBaseBackoff,
		maxBackoff:   defaultGraphMaxBackoff,
		maxTotalWait: defaultGraphMaxTotalWait,
		now:          time.Now,
		jitter:       defaultRetryJitter,
		sleep:        sleepWithContext,
	}
}

func (c graphRetryConfig) normalized() graphRetryConfig {
	if c.maxRetries <= 0 {
		c.maxRetries = defaultGraphMaxRetries
	}
	if c.baseBackoff <= 0 {
		c.baseBackoff = defaultGraphBaseBackoff
	}
	if c.maxBackoff <= 0 {
		c.maxBackoff = defaultGraphMaxBackoff
	}
	if c.maxTotalWait <= 0 {
		c.maxTotalWait = defaultGraphMaxTotalWait
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.jitter == nil {
		c.jitter = defaultRetryJitter
	}
	if c.sleep == nil {
		c.sleep = sleepWithContext
	}
	return c
}

func (c graphRetryConfig) backoffDelay(attempt int) time.Duration {
	delay := c.baseBackoff
	for i := 0; i < attempt; i++ {
		if delay >= c.maxBackoff/2 {
			delay = c.maxBackoff
			break
		}
		delay *= 2
	}
	if delay > c.maxBackoff {
		delay = c.maxBackoff
	}
	delay += c.jitter(delay)
	if delay > c.maxBackoff {
		delay = c.maxBackoff
	}
	return delay
}

// cappedRetryAfter returns a Retry-After duration clamped to the configured
// total-wait cap, falling back to fallback when the header is missing, invalid,
// or non-positive.
func (c graphRetryConfig) cappedRetryAfter(headerValue string, fallback time.Duration) time.Duration {
	cfg := c.normalized()
	delay := fallback
	if d, ok := parseRetryAfterHeader(headerValue, cfg.now()); ok && d > 0 {
		delay = d
	}
	if delay > cfg.maxTotalWait {
		delay = cfg.maxTotalWait
	}
	return delay
}

type graphRequestOptions struct {
	method        string
	url           string
	body          []byte
	headers       map[string]string
	authorize     bool
	checkRedirect func(*http.Request, []*http.Request) error
}

// doGraphRequest executes a Microsoft Graph HTTP request with centralized
// throttling retry handling:
//   - Retries HTTP 429 and 503 responses up to cfg.maxRetries.
//   - Honours Retry-After (integer seconds or HTTP-date), falling back to
//     bounded exponential backoff with jitter when absent.
//   - Caps both individual waits and cumulative wait time at cfg.maxTotalWait.
//   - Aborts immediately when ctx is cancelled.
func doGraphRequest(ctx context.Context, baseClient *http.Client, token string, retryCfg graphRetryConfig, opts graphRequestOptions) (*http.Response, error) {
	cfg := retryCfg.normalized()
	client := baseClient
	if opts.checkRedirect != nil {
		cloned := *baseClient
		cloned.CheckRedirect = opts.checkRedirect
		client = &cloned
	}

	var totalWaited time.Duration
	for attempt := 0; ; attempt++ {
		var bodyReader io.Reader
		if opts.body != nil {
			bodyReader = bytes.NewReader(opts.body)
		}
		req, err := http.NewRequestWithContext(ctx, opts.method, opts.url, bodyReader)
		if err != nil {
			return nil, err
		}
		if opts.body != nil {
			req.ContentLength = int64(len(opts.body))
		}
		if opts.authorize {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range opts.headers {
			req.Header.Set(k, v)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}

		if (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt >= cfg.maxRetries {
			return resp, nil
		}

		remaining := cfg.maxTotalWait - totalWaited
		if remaining <= 0 {
			return resp, nil
		}

		delay, explicit := parseRetryAfterHeader(resp.Header.Get("Retry-After"), cfg.now())
		if !explicit {
			delay = cfg.backoffDelay(attempt)
		}
		if delay > remaining {
			delay = remaining
		}

		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		if err := cfg.sleep(ctx, delay); err != nil {
			return nil, err
		}
		totalWaited += delay
	}
}
