// Package sde reads the ids the mirror needs from CCP's static data
// export in JSONL format.
package sde

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
)

const base = "https://developers.eveonline.com/static-data/tranquility/"

// LatestURL describes the most recent SDE build.
const LatestURL = base + "latest.jsonl"

// ZipURL returns the JSONL archive of a build.
func ZipURL(build int64) string {
	return fmt.Sprintf("%seve-online-static-data-%d-jsonl.zip", base, build)
}

// Info identifies an SDE build.
type Info struct {
	BuildNumber int64  `json:"buildNumber"`
	ReleaseDate string `json:"releaseDate"`
}

// FetchLatest returns the most recent build.
func FetchLatest(ctx context.Context, hc *http.Client, userAgent string) (Info, error) {
	var info Info
	body, err := get(ctx, hc, userAgent, LatestURL)
	if err != nil {
		return info, err
	}
	defer body.Close()
	err = json.NewDecoder(body).Decode(&info)
	return info, err
}

// Download saves url to path.
func Download(ctx context.Context, hc *http.Client, userAgent, url, path string) error {
	body, err := get(ctx, hc, userAgent, url)
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func get(ctx context.Context, hc *http.Client, userAgent, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("sde: GET %s: %s", url, resp.Status)
	}
	return resp.Body, nil
}

// Archive is an opened SDE zip.
type Archive struct {
	z *zip.ReadCloser
}

// Open opens an SDE zip.
func Open(path string) (*Archive, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	return &Archive{z: z}, nil
}

// Close closes the archive.
func (a *Archive) Close() error { return a.z.Close() }

// Info reads _sde.jsonl.
func (a *Archive) Info() (Info, error) {
	var info Info
	err := a.each("_sde.jsonl", func(line []byte) error {
		return json.Unmarshal(line, &info)
	})
	return info, err
}

// Keys returns the sorted integer _key values of a JSONL file, for example
// all type ids from types.jsonl.
func (a *Archive) Keys(name string) ([]int64, error) {
	var keys []int64
	err := a.each(name, func(line []byte) error {
		var rec struct {
			Key json.Number `json:"_key"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			return err
		}
		k, err := rec.Key.Int64()
		if err != nil {
			return fmt.Errorf("non numeric _key %q", rec.Key)
		}
		keys = append(keys, k)
		return nil
	})
	slices.Sort(keys)
	return slices.Compact(keys), err
}

func (a *Archive) each(name string, fn func([]byte) error) error {
	f, err := a.z.Open(name)
	if err != nil {
		return fmt.Errorf("sde: %s: %w", name, err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 1 {
			if ferr := fn(line); ferr != nil {
				return fmt.Errorf("sde: %s: %w", name, ferr)
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
