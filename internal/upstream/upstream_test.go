package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			if r.Header.Get("If-None-Match") == "abc" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Cache-Control", "public, max-age=3600")
			w.Header().Set("ETag", "abc")
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("png"))
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/bad":
			http.Error(w, "bad size", http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, UserAgent: "test"})
	ctx := context.Background()

	r, err := c.Fetch(ctx, "/ok", "")
	if err != nil || r.Status != 200 || string(r.Body) != "png" || r.MaxAge != time.Hour || r.ETag != "abc" || r.ContentType != "image/png" {
		t.Fatalf("ok: %+v %v", r, err)
	}
	if r, err = c.Fetch(ctx, "/ok", "abc"); err != nil || r.Status != 304 {
		t.Fatalf("304: %+v %v", r, err)
	}
	if r, err = c.Fetch(ctx, "/missing", ""); err != nil || r.Status != 404 {
		t.Fatalf("404: %+v %v", r, err)
	}
	if r, err = c.Fetch(ctx, "/bad", ""); err != nil || r.Status != 400 {
		t.Fatalf("400: %+v %v", r, err)
	}
	var se *StatusError
	if _, err = c.Fetch(ctx, "/boom", ""); !errors.As(err, &se) || se.Status != 502 {
		t.Fatalf("502: %v", err)
	}
}

func TestFetchBusy(t *testing.T) {
	c := New(Config{BaseURL: "http://127.0.0.1:1", MaxConcurrency: 1, Timeout: 50 * time.Millisecond})
	c.sem <- struct{}{} // the only slot is taken
	if _, err := c.Fetch(context.Background(), "/other", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
}

func TestFetchRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL})
	r, err := c.FetchRetry(context.Background(), "/x", "", 3)
	if err != nil || string(r.Body) != "ok" || calls.Load() != 2 {
		t.Fatalf("got %+v %v after %d calls", r, err, calls.Load())
	}
}
