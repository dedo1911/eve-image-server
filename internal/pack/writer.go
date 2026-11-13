package pack

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Write encodes items as a pack.
func Write(w io.Writer, items []Item) error {
	entries, blobs, blobLen, err := layout(items)
	if err != nil {
		return err
	}
	var h [headerSize]byte
	copy(h[0:8], magic)
	binary.LittleEndian.PutUint32(h[8:], version)
	binary.LittleEndian.PutUint32(h[12:], uint32(len(entries)))
	binary.LittleEndian.PutUint64(h[16:], headerSize)
	binary.LittleEndian.PutUint64(h[24:], blobLen)
	binary.LittleEndian.PutUint64(h[32:], headerSize+blobLen)

	bw := bufio.NewWriterSize(w, 1<<20)
	if _, err := bw.Write(h[:]); err != nil {
		return err
	}
	for _, b := range blobs {
		if _, err := bw.Write(b); err != nil {
			return err
		}
	}
	var rec [entrySize]byte
	for i := range entries {
		putEntry(rec[:], &entries[i])
		if _, err := bw.Write(rec[:]); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// WriteFile writes items to path atomically. If path already holds the
// exact same bytes it is left untouched, mtime included, so container
// builds keep reusing the cached layer. It reports whether the file
// changed and the sha256 of its content.
func WriteFile(path string, items []Item) (changed bool, sum [32]byte, err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".pack-*.tmp")
	if err != nil {
		return false, sum, err
	}
	defer func() {
		if tmp != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	if err := Write(io.MultiWriter(tmp, h), items); err != nil {
		return false, sum, err
	}
	copy(sum[:], h.Sum(nil))
	if err := tmp.Sync(); err != nil {
		return false, sum, err
	}
	if err := tmp.Close(); err != nil {
		return false, sum, err
	}

	if old, err := fileSHA256(path); err == nil && old == sum {
		os.Remove(tmp.Name())
		tmp = nil
		return false, sum, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, sum, err
	}

	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return false, sum, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, sum, err
	}
	tmp = nil
	return true, sum, nil
}

func fileSHA256(path string) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// Encode is Write into a byte slice, for tests and small packs.
func Encode(items []Item) ([]byte, error) {
	var buf bytes.Buffer
	if err := Write(&buf, items); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
