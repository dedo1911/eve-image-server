// Package manifest describes how a pack was built. It sits next to the
// pack, in its own file, so the pack itself stays byte-identical when
// nothing changed.
package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Version of the manifest format.
const Version = 1

// Manifest is the build record of a pack.
type Manifest struct {
	Version  int   `json:"version"`
	SDEBuild int64 `json:"sde_build"`
	// SDERelease names the SDE API release, such as "20261118T112246Z".
	// Build numbers are not unique, releases are. Empty for packs mirrored
	// from the old zip export.
	SDERelease     string    `json:"sde_release,omitempty"`
	SDEReleaseDate string    `json:"sde_release_date,omitempty"`
	GeneratedAt    time.Time `json:"generated_at"`
	Upstream       string    `json:"upstream"`
	// Encoder fingerprints the WebP settings. When it changes, the mirror
	// encodes every image again instead of reusing the previous pack.
	Encoder    string `json:"encoder"`
	PackSHA256 string `json:"pack_sha256"`
	PackBytes  int64  `json:"pack_bytes"`
	Entries    int    `json:"entries"`
	// Items maps an upstream path such as "/types/34/icon" to what was
	// downloaded for it.
	Items map[string]Item `json:"items"`
}

// Item is one downloaded upstream object.
type Item struct {
	ETag   string `json:"etag,omitempty"`
	SHA256 string `json:"sha256"`
}

// Load reads a manifest.
func Load(path string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Save writes the manifest atomically.
func (m *Manifest) Save(path string) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".manifest-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
