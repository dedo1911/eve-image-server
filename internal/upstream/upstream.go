// Package upstream talks to images.evetech.net.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the public EVE image server.
const DefaultBaseURL = "https://images.evetech.net"

// ErrBusy is returned when MaxConcurrency requests are already in flight
// and the context ends before a slot frees up.
var ErrBusy = errors.New("upstream: too many concurrent requests")

// StatusError is an upstream response that is neither usable nor cacheable,
// such as 429 or 5xx.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("upstream: status %d", e.Status) }

// Config configures a Client.
type Config struct {
	BaseURL        string
	Timeout        time.Duration // per request, including the wait for a slot
	MaxConcurrency int
	UserAgent      string
	MaxBodyBytes   int64
}

// Client fetches images with a bounded number of concurrent requests.
type Client struct {
	base    string
	hc      *http.Client
	sem     chan struct{}
	ua      string
	timeout time.Duration
	maxBody int64
}

// Response is a usable upstream answer. Status is 200, 304, 400 or 404.
type Response struct {
	Status      int
	Body        []byte
	ContentType string
	ETag        string
	MaxAge      time.Duration // from Cache-Control, 0 when absent
}

// New returns a Client.
func New(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = 64
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = 16 << 20
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          cfg.MaxConcurrency,
		MaxIdleConnsPerHost:   cfg.MaxConcurrency,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &Client{
		base:    strings.TrimRight(cfg.BaseURL, "/"),
		hc:      &http.Client{Transport: tr},
		sem:     make(chan struct{}, cfg.MaxConcurrency),
		ua:      cfg.UserAgent,
		timeout: cfg.Timeout,
		maxBody: cfg.MaxBodyBytes,
	}
}

// Fetch GETs path (with query string). A non-empty etag is sent as
// If-None-Match and a 304 comes back as a Response with Status 304.
func (c *Client) Fetch(ctx context.Context, path, etag string) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ErrBusy
	}
	defer func() { <-c.sem }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	if c.ua != "" {
		req.Header.Set("User-Agent", c.ua)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
	case http.StatusNotModified:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return &Response{Status: http.StatusNotModified, ETag: resp.Header.Get("ETag"), MaxAge: maxAge(resp.Header)}, nil
	default:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &StatusError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > c.maxBody {
		return nil, fmt.Errorf("upstream: body larger than %d bytes", c.maxBody)
	}
	return &Response{
		Status:      resp.StatusCode,
		Body:        body,
		ContentType: resp.Header.Get("Content-Type"),
		ETag:        resp.Header.Get("ETag"),
		MaxAge:      maxAge(resp.Header),
	}, nil
}

// FetchRetry is Fetch with retries on network errors, timeouts, 429 and
// 5xx, using exponential backoff with jitter and honoring Retry-After.
func (c *Client) FetchRetry(ctx context.Context, path, etag string, attempts int) (*Response, error) {
	var err error
	for i := range attempts {
		var resp *Response
		resp, err = c.Fetch(ctx, path, etag)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || i == attempts-1 {
			break
		}
		wait := time.Duration(1<<i) * time.Second
		if se, ok := errors.AsType[*StatusError](err); ok {
			if se.Status < 500 && se.Status != http.StatusTooManyRequests {
				break
			}
			if se.RetryAfter > wait {
				wait = se.RetryAfter
			}
		}
		wait += rand.N(wait/2 + 1)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, err
}

func maxAge(h http.Header) time.Duration {
	for _, v := range h.Values("Cache-Control") {
		for d := range strings.SplitSeq(v, ",") {
			d = strings.TrimSpace(d)
			if s, ok := strings.CutPrefix(d, "max-age="); ok {
				if n, err := strconv.Atoi(s); err == nil && n >= 0 {
					return time.Duration(n) * time.Second
				}
			}
		}
	}
	return 0
}

func retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}
