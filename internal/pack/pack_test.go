package pack

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sampleItems() []Item {
	return []Item{
		{Key: 30, Data: []byte("render-bytes"), Width: 512, Height: 512, Format: FormatJPEG},
		{Key: 10, Data: []byte("icon-bytes"), Width: 64, Height: 64, Format: FormatPNG},
		{Key: 20, Data: []byte("icon-bytes"), Width: 64, Height: 64, Format: FormatPNG},
		{Key: 5, Data: []byte("[\"icon\"]\n"), Format: FormatJSON},
	}
}

func TestRoundTrip(t *testing.T) {
	items := sampleItems()
	b, err := Encode(items)
	if err != nil {
		t.Fatal(err)
	}
	p, err := OpenBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	if p.Len() != len(items) {
		t.Fatalf("Len = %d", p.Len())
	}
	// Two keys share "icon-bytes": stored once.
	want := int64(len("render-bytes") + len("icon-bytes") + len("[\"icon\"]\n"))
	if p.BlobSize() != want {
		t.Fatalf("BlobSize = %d, want %d", p.BlobSize(), want)
	}
	for _, it := range items {
		e, ok := p.Lookup(it.Key)
		if !ok {
			t.Fatalf("key %d missing", it.Key)
		}
		if got := p.Data(e); !bytes.Equal(got, it.Data) {
			t.Fatalf("key %d data = %q", it.Key, got)
		}
		if e.Width != it.Width || e.Height != it.Height || e.Format != it.Format {
			t.Fatalf("key %d meta = %+v", it.Key, e)
		}
		sum := sha256.Sum256(it.Data)
		if !bytes.Equal(e.Hash[:], sum[:8]) {
			t.Fatalf("key %d hash mismatch", it.Key)
		}
	}
	if _, ok := p.Lookup(99); ok {
		t.Fatal("unexpected key 99")
	}
	for i := 1; i < len(p.Entries()); i++ {
		if p.Entries()[i-1].Key >= p.Entries()[i].Key {
			t.Fatal("entries not sorted")
		}
	}
}

func TestDeterministic(t *testing.T) {
	a, err := Encode(sampleItems())
	if err != nil {
		t.Fatal(err)
	}
	items := sampleItems()
	items[0], items[3] = items[3], items[0]
	b, err := Encode(items)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("same items in different order produced different packs")
	}
}

func TestRejectsBadInput(t *testing.T) {
	if _, err := Encode([]Item{{Key: 1, Data: []byte("a")}, {Key: 1, Data: []byte("b")}}); err == nil {
		t.Fatal("duplicate key accepted")
	}
	if _, err := Encode([]Item{{Key: 1}}); err == nil {
		t.Fatal("empty data accepted")
	}
	b, _ := Encode(sampleItems())
	for _, bad := range [][]byte{nil, b[:10], b[:len(b)-1], append([]byte("XXXXXXXX"), b[8:]...)} {
		if _, err := OpenBytes(bad); err == nil {
			t.Fatalf("corrupt pack of %d bytes accepted", len(bad))
		}
	}
}

func TestWriteFileKeepsIdenticalFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "images.pack")
	changed, sum1, err := WriteFile(path, sampleItems())
	if err != nil || !changed {
		t.Fatalf("first write: changed=%v err=%v", changed, err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	changed, sum2, err := WriteFile(path, sampleItems())
	if err != nil || changed || sum1 != sum2 {
		t.Fatalf("second write: changed=%v err=%v", changed, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(old) {
		t.Fatalf("mtime changed: %v", st.ModTime())
	}
	items := append(sampleItems(), Item{Key: 40, Data: []byte("new"), Format: FormatPNG})
	if changed, _, err = WriteFile(path, items); err != nil || !changed {
		t.Fatalf("third write: changed=%v err=%v", changed, err)
	}
	p, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.Len() != 5 {
		t.Fatalf("Len = %d", p.Len())
	}
	if e, ok := p.Lookup(40); !ok || string(p.Data(e)) != "new" {
		t.Fatal("key 40 missing after rewrite")
	}
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".pack-*"))
	if len(matches) != 0 {
		t.Fatalf("temp files left: %v", matches)
	}
}
