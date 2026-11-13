// Package eveurl parses and validates image server URLs the same way
// images.evetech.net does, and turns them into pack keys and normalized
// upstream paths.
package eveurl

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/dedo1911/eve-image-server/internal/pack"
)

// Category is the first path segment of an image URL.
type Category uint8

const (
	CategoryNone Category = iota
	Alliances
	Characters
	Corporations
	Types
)

var categoryNames = [...]string{
	Alliances:    "alliances",
	Characters:   "characters",
	Corporations: "corporations",
	Types:        "types",
}

func (c Category) String() string {
	if int(c) < len(categoryNames) {
		return categoryNames[c]
	}
	return ""
}

// ParseCategory maps a path segment to a Category. Matching is case
// sensitive, like upstream.
func ParseCategory(s string) (Category, bool) {
	switch s {
	case "alliances":
		return Alliances, true
	case "characters":
		return Characters, true
	case "corporations":
		return Corporations, true
	case "types":
		return Types, true
	}
	return CategoryNone, false
}

// Variation is the third path segment. VariationNone means the request
// asks for the JSON list of variations.
type Variation uint8

const (
	VariationNone Variation = iota
	Logo
	Portrait
	Icon
	Render
	BP
	BPC
	Relic
	Reaction // reaction formulas; upstream has it, its docs do not mention it
	variationCount
)

var variationNames = [...]string{
	Logo:     "logo",
	Portrait: "portrait",
	Icon:     "icon",
	Render:   "render",
	BP:       "bp",
	BPC:      "bpc",
	Relic:    "relic",
	Reaction: "reaction",
}

func (v Variation) String() string {
	if int(v) < len(variationNames) {
		return variationNames[v]
	}
	return ""
}

// ParseVariation maps a variation name to a Variation.
func ParseVariation(s string) (Variation, bool) {
	for v := Logo; v < variationCount; v++ {
		if variationNames[v] == s {
			return v, true
		}
	}
	return VariationNone, false
}

// Allowed reports whether a variation exists for a category at all.
// Whether a specific type has it is decided by its variation list.
func (c Category) Allowed(v Variation) bool {
	switch c {
	case Alliances, Corporations:
		return v == Logo
	case Characters:
		return v == Portrait
	case Types:
		return v == Icon || v == Render || v == BP || v == BPC || v == Relic || v == Reaction
	}
	return false
}

// Tenant selects the EVE server the image belongs to.
type Tenant uint8

const (
	Tranquility Tenant = iota
	Singularity
)

func (t Tenant) String() string {
	if t == Singularity {
		return "singularity"
	}
	return "tranquility"
}

// Sizes accepted by the size query parameter.
var Sizes = [...]int{32, 64, 128, 256, 512, 1024}

// ValidSize reports whether n is an accepted size.
func ValidSize(n int) bool {
	for _, s := range Sizes {
		if s == n {
			return true
		}
	}
	return false
}

// DefaultFormat is served when the request has no format parameter.
const DefaultFormat = pack.FormatWEBP

// ParseFormat maps the format query parameter to a pack.Format.
func ParseFormat(s string) (pack.Format, bool) {
	switch s {
	case "webp":
		return pack.FormatWEBP, true
	case "png":
		return pack.FormatPNG, true
	case "jpeg":
		return pack.FormatJPEG, true
	}
	return pack.FormatUnknown, false
}

// MaxID is the largest id that fits in a pack key.
const MaxID = 1<<52 - 1

// Request is a parsed and validated image URL.
type Request struct {
	Category  Category
	ID        uint64
	Variation Variation   // VariationNone for the variation list
	Size      int         // 0 means original size
	Format    pack.Format // output format; FormatJSON for variation lists
	Tenant    Tenant
}

// IsList reports whether the request asks for the JSON variation list.
func (r Request) IsList() bool { return r.Variation == VariationNone }

// Key returns the pack key of the request for an entry stored in format f.
func (r Request) Key(f pack.Format) uint64 { return Key(r.Category, r.Variation, f, r.ID) }

// Key packs category, variation, stored format and id into one uint64.
// id must be <= MaxID.
func Key(c Category, v Variation, f pack.Format, id uint64) uint64 {
	return uint64(c)<<60 | uint64(v)<<56 | uint64(f&0xf)<<52 | id&MaxID
}

// SplitKey is the inverse of Key.
func SplitKey(k uint64) (Category, Variation, pack.Format, uint64) {
	return Category(k >> 60), Variation(k >> 56 & 0xf), pack.Format(k >> 52 & 0xf), k & MaxID
}

// KeyPath renders a pack key as an upstream path without query string,
// for example "/types/34/icon".
func KeyPath(k uint64) string {
	c, v, _, id := SplitKey(k)
	return Request{Category: c, Variation: v, ID: id}.Path()
}

// Path returns the normalized path without query string.
func (r Request) Path() string {
	var b strings.Builder
	b.Grow(40)
	b.WriteByte('/')
	b.WriteString(r.Category.String())
	b.WriteByte('/')
	b.WriteString(strconv.FormatUint(r.ID, 10))
	if r.Variation != VariationNone {
		b.WriteByte('/')
		b.WriteString(r.Variation.String())
	}
	return b.String()
}

// UpstreamPath returns the normalized path plus the query parameters that
// change the upstream response. Format is not among them: upstream does not
// know it, conversion happens here. Client supplied parameters are never
// forwarded, so random query strings cannot bust the caches.
func (r Request) UpstreamPath() string {
	p := r.Path()
	sep := byte('?')
	if r.Size > 0 && !r.IsList() {
		p += string(sep) + "size=" + strconv.Itoa(r.Size)
		sep = '&'
	}
	if r.Tenant == Singularity {
		p += string(sep) + "tenant=singularity"
	}
	return p
}

// Error is a validation failure with the status and body upstream returns.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return strconv.Itoa(e.Status) + " " + e.Body }

// Errors returned by Parse. Bodies match images.evetech.net byte for byte.
var (
	ErrRouteNotFound          = &Error{404, "404 page not found\n"}
	ErrNotFound               = &Error{404, ""}
	ErrBadTenant              = &Error{400, "bad tenant"}
	ErrBadCategory            = &Error{400, "bad category"}
	ErrBadCategoryOrVariation = &Error{400, "bad category or variation"}
	ErrBadSize                = &Error{400, "bad size"}
	ErrBadFormat              = &Error{400, "bad format"}
)

// Parse validates an already decoded URL path and the raw query string.
// The checks run in the order upstream applies them: path shape, tenant,
// category, id, variation, size. Format, which upstream does not have,
// comes last.
func Parse(path, rawQuery string) (Request, *Error) {
	var r Request
	if len(path) < 2 || path[0] != '/' {
		return r, ErrRouteNotFound
	}
	p := strings.TrimSuffix(path[1:], "/")
	var seg [3]string
	n := 0
	for {
		i := strings.IndexByte(p, '/')
		if n == 3 {
			return r, ErrRouteNotFound
		}
		if i < 0 {
			seg[n] = p
			n++
			break
		}
		seg[n] = p[:i]
		n++
		p = p[i+1:]
	}
	if n < 2 {
		return r, ErrRouteNotFound
	}
	for i := range n {
		if seg[i] == "" {
			return r, ErrRouteNotFound
		}
	}

	if t, ok := queryFirst(rawQuery, "tenant"); ok {
		switch t {
		case "tranquility":
			r.Tenant = Tranquility
		case "singularity":
			r.Tenant = Singularity
		default:
			return r, ErrBadTenant
		}
	}

	c, ok := ParseCategory(seg[0])
	if !ok {
		if n == 2 {
			return r, ErrBadCategory
		}
		return r, ErrBadCategoryOrVariation
	}
	r.Category = c

	id, ok := parseID(seg[1])
	if !ok {
		return r, ErrNotFound
	}
	r.ID = id

	if n == 2 {
		// Upstream ignores size on variation lists, and so do we with format.
		r.Format = pack.FormatJSON
		return r, nil
	}

	v, ok := ParseVariation(seg[2])
	if !ok || !c.Allowed(v) {
		return r, ErrBadCategoryOrVariation
	}
	r.Variation = v

	if s, ok := queryFirst(rawQuery, "size"); ok {
		size, err := strconv.Atoi(s)
		if err != nil || !ValidSize(size) {
			return r, ErrBadSize
		}
		r.Size = size
	}

	r.Format = DefaultFormat
	if s, ok := queryFirst(rawQuery, "format"); ok {
		f, ok := ParseFormat(s)
		if !ok {
			return r, ErrBadFormat
		}
		r.Format = f
	}
	return r, nil
}

// parseID accepts a positive decimal without sign or leading zeros.
func parseID(s string) (uint64, bool) {
	if s == "" || s[0] == '0' || len(s) > 16 {
		return 0, false
	}
	var id uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		id = id*10 + uint64(c-'0')
	}
	if id > MaxID {
		return 0, false
	}
	return id, true
}

// queryFirst returns the first value of name in a raw query string, the
// way url.Values.Get would, without allocating a map. Pairs that
// url.ParseQuery rejects are skipped.
func queryFirst(raw, name string) (string, bool) {
	for raw != "" {
		var pair string
		pair, raw, _ = strings.Cut(raw, "&")
		if pair == "" || strings.Contains(pair, ";") {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		if strings.ContainsAny(k, "%+") {
			var err error
			if k, err = url.QueryUnescape(k); err != nil {
				continue
			}
		}
		if k != name {
			continue
		}
		if strings.ContainsAny(v, "%+") {
			var err error
			if v, err = url.QueryUnescape(v); err != nil {
				continue
			}
		}
		return v, true
	}
	return "", false
}
