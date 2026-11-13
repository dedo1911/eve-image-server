// Package pack implements the single-file image archive the server maps
// into memory.
//
// Layout, little endian:
//
//	header  64 bytes  magic "EVEIMGP1", version, entry count, offsets
//	blobs             deduplicated contents, concatenated
//	index   40 bytes per entry, sorted by key
//
// The writer sorts entries and writes no timestamps, so the same input
// always produces the same bytes.
package pack

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// Format is the content type of an entry.
type Format uint8

const (
	FormatUnknown Format = iota
	FormatPNG
	FormatJPEG
	FormatJSON
	FormatWEBP
)

func (f Format) String() string {
	switch f {
	case FormatPNG:
		return "png"
	case FormatJPEG:
		return "jpeg"
	case FormatJSON:
		return "json"
	case FormatWEBP:
		return "webp"
	}
	return "unknown"
}

// ContentType returns the Content-Type header upstream sends for f.
func (f Format) ContentType() string {
	switch f {
	case FormatPNG:
		return "image/png"
	case FormatJPEG:
		return "image/jpeg"
	case FormatJSON:
		return "application/json; charset=utf-8"
	case FormatWEBP:
		return "image/webp"
	}
	return "application/octet-stream"
}

const (
	magic      = "EVEIMGP1"
	version    = 1
	headerSize = 64
	entrySize  = 40
)

// Entry describes one item of the pack.
type Entry struct {
	Key    uint64
	Off    uint64 // offset inside the blob section
	Len    uint32
	Width  uint16
	Height uint16
	Format Format
	Hash   [8]byte // first 8 bytes of the content sha256
}

// Item is an entry to write.
type Item struct {
	Key    uint64
	Data   []byte
	Width  uint16
	Height uint16
	Format Format
}

var errCorrupt = errors.New("pack: corrupt file")

func putEntry(b []byte, e *Entry) {
	binary.LittleEndian.PutUint64(b[0:], e.Key)
	binary.LittleEndian.PutUint64(b[8:], e.Off)
	binary.LittleEndian.PutUint32(b[16:], e.Len)
	binary.LittleEndian.PutUint16(b[20:], e.Width)
	binary.LittleEndian.PutUint16(b[22:], e.Height)
	b[24] = byte(e.Format)
	clear(b[25:32])
	copy(b[32:40], e.Hash[:])
}

func getEntry(b []byte) Entry {
	var e Entry
	e.Key = binary.LittleEndian.Uint64(b[0:])
	e.Off = binary.LittleEndian.Uint64(b[8:])
	e.Len = binary.LittleEndian.Uint32(b[16:])
	e.Width = binary.LittleEndian.Uint16(b[20:])
	e.Height = binary.LittleEndian.Uint16(b[22:])
	e.Format = Format(b[24])
	copy(e.Hash[:], b[32:40])
	return e
}

// layout computes entries and the blob order for items. Items are sorted
// by key and identical contents are stored once, in order of first use.
func layout(items []Item) ([]Entry, [][]byte, uint64, error) {
	sorted := slices.Clone(items)
	slices.SortFunc(sorted, func(a, b Item) int {
		switch {
		case a.Key < b.Key:
			return -1
		case a.Key > b.Key:
			return 1
		}
		return 0
	})
	entries := make([]Entry, len(sorted))
	seen := make(map[[32]byte]uint64, len(sorted))
	var blobs [][]byte
	var off uint64
	for i := range sorted {
		it := &sorted[i]
		if i > 0 && sorted[i-1].Key == it.Key {
			return nil, nil, 0, fmt.Errorf("pack: duplicate key %#x", it.Key)
		}
		if len(it.Data) == 0 {
			return nil, nil, 0, fmt.Errorf("pack: empty data for key %#x", it.Key)
		}
		if uint64(len(it.Data)) > 1<<32-1 {
			return nil, nil, 0, fmt.Errorf("pack: data too large for key %#x", it.Key)
		}
		sum := sha256.Sum256(it.Data)
		blobOff, ok := seen[sum]
		if !ok {
			blobOff = off
			seen[sum] = off
			blobs = append(blobs, it.Data)
			off += uint64(len(it.Data))
		}
		e := Entry{
			Key:    it.Key,
			Off:    blobOff,
			Len:    uint32(len(it.Data)),
			Width:  it.Width,
			Height: it.Height,
			Format: it.Format,
		}
		copy(e.Hash[:], sum[:8])
		entries[i] = e
	}
	return entries, blobs, off, nil
}
