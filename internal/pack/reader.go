package pack

import (
	"encoding/binary"
	"fmt"
	"os"
)

// Pack is an opened, read-only pack.
type Pack struct {
	blob    []byte
	entries []Entry
	index   map[uint64]int32
	size    int64
	unmap   func() error
}

// Open maps the pack at path into memory. On Linux and other unix systems
// it uses mmap, so the contents live in the page cache and not in the Go
// heap.
func Open(path string) (*Pack, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	data, unmap, err := mapFile(f, st.Size())
	if err != nil {
		return nil, fmt.Errorf("pack: map %s: %w", path, err)
	}
	p, err := parse(data)
	if err != nil {
		unmap()
		return nil, fmt.Errorf("pack: %s: %w", path, err)
	}
	p.unmap = unmap
	return p, nil
}

// OpenBytes reads a pack from memory.
func OpenBytes(data []byte) (*Pack, error) {
	p, err := parse(data)
	if err != nil {
		return nil, err
	}
	p.unmap = func() error { return nil }
	return p, nil
}

func parse(data []byte) (*Pack, error) {
	if len(data) < headerSize || string(data[0:8]) != magic {
		return nil, errCorrupt
	}
	if v := binary.LittleEndian.Uint32(data[8:]); v != version {
		return nil, fmt.Errorf("unsupported version %d", v)
	}
	count := uint64(binary.LittleEndian.Uint32(data[12:]))
	blobOff := binary.LittleEndian.Uint64(data[16:])
	blobLen := binary.LittleEndian.Uint64(data[24:])
	indexOff := binary.LittleEndian.Uint64(data[32:])
	size := uint64(len(data))
	if blobOff != headerSize || blobLen > size || blobOff+blobLen != indexOff || indexOff+count*entrySize != size {
		return nil, errCorrupt
	}
	p := &Pack{
		blob:    data[blobOff:indexOff:indexOff],
		entries: make([]Entry, count),
		index:   make(map[uint64]int32, count),
		size:    int64(size),
	}
	var prev uint64
	for i := range p.entries {
		off := indexOff + uint64(i)*entrySize
		e := getEntry(data[off : off+entrySize])
		if i > 0 && e.Key <= prev {
			return nil, fmt.Errorf("index not sorted at %d", i)
		}
		if e.Off+uint64(e.Len) > blobLen || e.Len == 0 {
			return nil, fmt.Errorf("entry %#x out of bounds", e.Key)
		}
		prev = e.Key
		p.entries[i] = e
		p.index[e.Key] = int32(i)
	}
	return p, nil
}

// Find returns the position of key in Entries.
func (p *Pack) Find(key uint64) (int, bool) {
	i, ok := p.index[key]
	return int(i), ok
}

// Lookup returns the entry for key.
func (p *Pack) Lookup(key uint64) (Entry, bool) {
	i, ok := p.index[key]
	if !ok {
		return Entry{}, false
	}
	return p.entries[i], true
}

// Data returns the content of e. The slice aliases the mapping: do not
// modify it and do not use it after Close.
func (p *Pack) Data(e Entry) []byte {
	return p.blob[e.Off : e.Off+uint64(e.Len) : e.Off+uint64(e.Len)]
}

// Entries returns all entries sorted by key.
func (p *Pack) Entries() []Entry { return p.entries }

// Len returns the number of entries.
func (p *Pack) Len() int { return len(p.entries) }

// FileSize returns the size of the pack file in bytes.
func (p *Pack) FileSize() int64 { return p.size }

// BlobSize returns the size of the deduplicated contents in bytes.
func (p *Pack) BlobSize() int64 { return int64(len(p.blob)) }

// Close releases the mapping.
func (p *Pack) Close() error {
	if p.unmap == nil {
		return nil
	}
	err := p.unmap()
	p.unmap = nil
	return err
}
