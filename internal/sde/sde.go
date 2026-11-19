// Package sde reads the ids the mirror needs from CCP's static data
// export, through the SDE API at sde.evetech.net.
//
// A release index lists the release, its build number and a JSON Lines
// file per table. Each table also has a JSON Schema, whose x-sde-key names
// the field that holds the record's id (typeID, corporationID, ...).
// Only the current and the previous release are kept, so release URLs are
// read fresh from the index on every run and never stored.
package sde

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// DefaultBaseURL lists the Tranquility releases.
const DefaultBaseURL = "https://sde.evetech.net/tranquility/"

// Client reads the SDE API.
type Client struct {
	HTTP      *http.Client
	UserAgent string
	// BaseURL lists the releases of a tenant; DefaultBaseURL when empty.
	BaseURL string
}

// Info identifies a release. Build numbers are not unique: several
// releases can share one, so Release is the identity.
type Info struct {
	Release     string `json:"release"`
	BuildNumber int64  `json:"buildNumber"`
	ReleaseDate string `json:"releaseDate"`
}

// Release is the index of one release.
type Release struct {
	Info
	Tables map[string]Table `json:"tables"`
}

// Table is one table of a release.
type Table struct {
	Version string `json:"version"`
	JSONL   struct {
		URL             string `json:"url"`
		RecordSchemaURL string `json:"recordSchemaUrl"`
	} `json:"jsonl"`
}

// Release reads the index of a release, such as "20261118T112246Z", or of
// the latest one when name is empty.
func (c *Client) Release(ctx context.Context, name string) (*Release, error) {
	if name == "" {
		name = "latest"
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	url := strings.TrimSuffix(base, "/") + "/" + name + "/"
	var r Release
	if err := c.getJSON(ctx, url, &r); err != nil {
		return nil, err
	}
	if r.Release == "" || r.BuildNumber == 0 || len(r.Tables) == 0 {
		return nil, fmt.Errorf("sde: %s: not a release index", url)
	}
	return &r, nil
}

// IDs returns the sorted, distinct ids of a table, for example every type
// id of "types". The id field comes from the table's schema.
func (c *Client) IDs(ctx context.Context, r *Release, table string) ([]int64, error) {
	t, ok := r.Tables[table]
	if !ok || t.JSONL.URL == "" || t.JSONL.RecordSchemaURL == "" {
		return nil, fmt.Errorf("sde: release %s has no JSONL table %q", r.Release, table)
	}
	var schema struct {
		Key string `json:"x-sde-key"`
	}
	if err := c.getJSON(ctx, t.JSONL.RecordSchemaURL, &schema); err != nil {
		return nil, err
	}
	if schema.Key == "" {
		return nil, fmt.Errorf("sde: %s: schema names no x-sde-key", table)
	}
	body, err := c.get(ctx, t.JSONL.URL)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	ids, err := keys(body, schema.Key)
	if err != nil {
		return nil, fmt.Errorf("sde: %s: %w", table, err)
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("sde: %s: no records", table)
	}
	return ids, nil
}

// keys reads the integer field key of every JSON Lines record in r.
func keys(r io.Reader, key string) ([]int64, error) {
	var ids []int64
	br := bufio.NewReaderSize(r, 1<<20)
	for n := 1; ; n++ {
		line, err := br.ReadBytes('\n')
		if len(line) > 1 {
			var rec map[string]json.RawMessage
			if err := json.Unmarshal(line, &rec); err != nil {
				return nil, fmt.Errorf("line %d: %w", n, err)
			}
			raw, ok := rec[key]
			if !ok {
				return nil, fmt.Errorf("line %d: no %s", n, key)
			}
			id, err := strconv.ParseInt(string(raw), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("line %d: %s is not an integer: %s", n, key, raw)
			}
			ids = append(ids, id)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func (c *Client) getJSON(ctx context.Context, url string, v any) error {
	body, err := c.get(ctx, url)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := json.NewDecoder(body).Decode(v); err != nil {
		return fmt.Errorf("sde: %s: %w", url, err)
	}
	return nil
}

// get follows redirects (table URLs point at content-addressed blobs) and
// undoes the gzip the API applies to every file. Go's transport does that
// on its own only when it asked for gzip itself.
func (c *Client) get(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("sde: GET %s: %s", url, resp.Status)
	}
	if !resp.Uncompressed && strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("sde: GET %s: %w", url, err)
		}
		return readCloser{zr, resp.Body}, nil
	}
	return resp.Body, nil
}

type readCloser struct {
	io.Reader
	body io.Closer
}

func (r readCloser) Close() error { return r.body.Close() }
