package eveurl

import (
	"testing"

	"github.com/dedo1911/eve-image-server/internal/pack"
)

// Cases mirror responses observed on images.evetech.net.
func TestParse(t *testing.T) {
	tests := []struct {
		url      string
		err      *Error
		want     Request
		upstream string
	}{
		{url: "/types/34/icon", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon}, upstream: "/types/34/icon"},
		{url: "/types/34/icon/", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon}, upstream: "/types/34/icon"},
		{url: "/types/22456/render?size=64", want: Request{Category: Types, ID: 22456, Format: pack.FormatWEBP, Variation: Render, Size: 64}, upstream: "/types/22456/render?size=64"},
		{url: "/types/34/icon?size=64&size=48", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon, Size: 64}, upstream: "/types/34/icon?size=64"},
		{url: "/types/34/icon?Size=48", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon}, upstream: "/types/34/icon"},
		{url: "/types/34/icon?size=0064", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon, Size: 64}, upstream: "/types/34/icon?size=64"},
		{url: "/types/34/icon?size=%2B64", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon, Size: 64}, upstream: "/types/34/icon?size=64"},
		{url: "/types/34/icon?size=64&foo=bar", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon, Size: 64}, upstream: "/types/34/icon?size=64"},
		{url: "/types/34/icon?tenant=singularity&size=32", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon, Size: 32, Tenant: Singularity}, upstream: "/types/34/icon?size=32&tenant=singularity"},
		{url: "/types/34/icon?tenant=tranquility", want: Request{Category: Types, ID: 34, Format: pack.FormatWEBP, Variation: Icon}, upstream: "/types/34/icon"},
		{url: "/types/34", want: Request{Format: pack.FormatJSON, Category: Types, ID: 34}, upstream: "/types/34"},
		{url: "/types/34?size=64", want: Request{Format: pack.FormatJSON, Category: Types, ID: 34}, upstream: "/types/34"},
		{url: "/types/34?size=48", want: Request{Format: pack.FormatJSON, Category: Types, ID: 34}, upstream: "/types/34"},
		{url: "/characters/91072482/portrait?size=64", want: Request{Category: Characters, ID: 91072482, Format: pack.FormatWEBP, Variation: Portrait, Size: 64}, upstream: "/characters/91072482/portrait?size=64"},
		{url: "/characters/999999999999/portrait", want: Request{Category: Characters, ID: 999999999999, Format: pack.FormatWEBP, Variation: Portrait}, upstream: "/characters/999999999999/portrait"},
		{url: "/corporations/500001/logo", want: Request{Category: Corporations, ID: 500001, Format: pack.FormatWEBP, Variation: Logo}, upstream: "/corporations/500001/logo"},
		{url: "/types/34/icon?format=png", want: Request{Category: Types, ID: 34, Variation: Icon, Format: pack.FormatPNG}, upstream: "/types/34/icon"},
		{url: "/types/22456/render?size=128&format=jpeg", want: Request{Category: Types, ID: 22456, Variation: Render, Size: 128, Format: pack.FormatJPEG}, upstream: "/types/22456/render?size=128"},
		{url: "/types/34/icon?format=webp&format=png", want: Request{Category: Types, ID: 34, Variation: Icon, Format: pack.FormatWEBP}, upstream: "/types/34/icon"},
		{url: "/types/34?format=gif", want: Request{Category: Types, ID: 34, Format: pack.FormatJSON}, upstream: "/types/34"},
		{url: "/types/16868/reaction?size=32", want: Request{Category: Types, ID: 16868, Variation: Reaction, Size: 32, Format: pack.FormatWEBP}, upstream: "/types/16868/reaction?size=32"},
		{url: "/alliances/1/logo", want: Request{Category: Alliances, ID: 1, Format: pack.FormatWEBP, Variation: Logo}, upstream: "/alliances/1/logo"},

		{url: "/types/34/icon?size=48", err: ErrBadSize},
		{url: "/types/34/icon?size=", err: ErrBadSize},
		{url: "/types/34/icon?size=64.0", err: ErrBadSize},
		{url: "/characters/91072482/portrait?size=48", err: ErrBadSize},
		{url: "/types/34/icon?format=gif", err: ErrBadFormat},
		{url: "/types/34/icon?format=", err: ErrBadFormat},
		{url: "/types/34/icon?format=PNG", err: ErrBadFormat},
		{url: "/types/34/icon?format=jpg", err: ErrBadFormat},
		{url: "/types/34/icon?size=48&format=gif", err: ErrBadSize},
		{url: "/types/34/icon?tenant=foo", err: ErrBadTenant},
		{url: "/types/34/icon?tenant=Singularity", err: ErrBadTenant},
		{url: "/types/34/icon?size=48&tenant=foo", err: ErrBadTenant},
		{url: "/types/34?tenant=foo", err: ErrBadTenant},
		{url: "/Types/34/icon", err: ErrBadCategoryOrVariation},
		{url: "/Types/34/icon?size=48", err: ErrBadCategoryOrVariation},
		{url: "/types/34/foo?size=48", err: ErrBadCategoryOrVariation},
		{url: "/characters/91072482/logo", err: ErrBadCategoryOrVariation},
		{url: "/corporations/1/reaction", err: ErrBadCategoryOrVariation},
		{url: "/foo/34", err: ErrBadCategory},
		{url: "/types/abc/icon", err: ErrNotFound},
		{url: "/types/abc/foo", err: ErrNotFound},
		{url: "/types/abc", err: ErrNotFound},
		{url: "/types/0/icon", err: ErrNotFound},
		{url: "/types/034/icon", err: ErrNotFound},
		{url: "/types/-1/icon", err: ErrNotFound},
		{url: "/types/18446744073709551617/icon", err: ErrNotFound},
		{url: "/types/4503599627370496/icon", err: ErrNotFound},
		{url: "/types/34//icon", err: ErrRouteNotFound},
		{url: "/types/34/icon/extra", err: ErrRouteNotFound},
		{url: "/types", err: ErrRouteNotFound},
		{url: "/types/", err: ErrRouteNotFound},
		{url: "/types/34//", err: ErrRouteNotFound},
		{url: "//", err: ErrRouteNotFound},
	}
	for _, tt := range tests {
		path, query, _ := cut(tt.url)
		got, err := Parse(path, query)
		if err != tt.err {
			t.Errorf("%s: err = %v, want %v", tt.url, err, tt.err)
			continue
		}
		if err != nil {
			continue
		}
		if got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.url, got, tt.want)
		}
		if up := got.UpstreamPath(); up != tt.upstream {
			t.Errorf("%s: upstream path %q, want %q", tt.url, up, tt.upstream)
		}
	}
}

func cut(u string) (string, string, bool) {
	for i := range len(u) {
		if u[i] == '?' {
			return u[:i], u[i+1:], true
		}
	}
	return u, "", false
}

func TestKeyRoundTrip(t *testing.T) {
	for _, c := range []Category{Alliances, Characters, Corporations, Types} {
		for v := VariationNone; v < variationCount; v++ {
			for _, f := range []pack.Format{pack.FormatPNG, pack.FormatJPEG, pack.FormatJSON, pack.FormatWEBP} {
				for _, id := range []uint64{1, 34, 2112000000, MaxID} {
					gc, gv, gf, gid := SplitKey(Key(c, v, f, id))
					if gc != c || gv != v || gf != f || gid != id {
						t.Fatalf("round trip %v/%v/%v/%d -> %v/%v/%v/%d", c, v, f, id, gc, gv, gf, gid)
					}
				}
			}
		}
	}
	if got := KeyPath(Key(Types, BPC, pack.FormatPNG, 11568)); got != "/types/11568/bpc" {
		t.Fatalf("KeyPath = %q", got)
	}
}

func TestQueryFirst(t *testing.T) {
	tests := []struct {
		raw, name, want string
		ok              bool
	}{
		{"size=64", "size", "64", true},
		{"a=1&size=32&size=64", "size", "32", true},
		{"si%7Ae=128", "size", "128", true},
		{"size=%3", "size", "", false},
		{"size;x=1&size=64", "size", "64", true},
		{"", "size", "", false},
		{"size", "size", "", true},
	}
	for _, tt := range tests {
		got, ok := queryFirst(tt.raw, tt.name)
		if got != tt.want || ok != tt.ok {
			t.Errorf("queryFirst(%q) = %q, %v; want %q, %v", tt.raw, got, ok, tt.want, tt.ok)
		}
	}
}
