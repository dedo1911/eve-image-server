package sde

import (
	"archive/zip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sde.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	files := map[string]string{
		"_sde.jsonl":  `{"_key": "sde", "buildNumber": 3698585, "releaseDate": "2026-11-13T11:06:47Z"}` + "\n",
		"types.jsonl": `{"_key": 34, "name": {"en": "Tritanium"}}` + "\n" + `{"_key": 22456, "published": true}` + "\n" + `{"_key": 34}`,
	}
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(content))
	}
	zw.Close()
	f.Close()

	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	info, err := a.Info()
	if err != nil || info.BuildNumber != 3698585 || info.ReleaseDate == "" {
		t.Fatalf("info = %+v, %v", info, err)
	}
	keys, err := a.Keys("types.jsonl")
	if err != nil || !slices.Equal(keys, []int64{34, 22456}) {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	if _, err := a.Keys("missing.jsonl"); err == nil {
		t.Fatal("missing file accepted")
	}
}
