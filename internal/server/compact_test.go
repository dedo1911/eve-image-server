package server

import "testing"

func TestCompact(t *testing.T) {
	// A downscale reserves the size of its source and fills a fraction.
	big := make([]byte, 100, 64<<10)
	got := compact(big)
	if len(got) != 100 || cap(got) > 128 {
		t.Fatalf("compact: len %d cap %d, want 100 and a small cap", len(got), cap(got))
	}
	if &got[0] == &big[0] {
		t.Fatal("compact kept the oversized allocation")
	}

	tight := make([]byte, 1000, 1010)
	if got := compact(tight); &got[0] != &tight[0] {
		t.Fatal("compact copied a slice with little spare capacity")
	}

	it := &item{body: compact(big)}
	if w := weigh("k", it); w > 400 {
		t.Fatalf("weigh = %d, want it near the body length", w)
	}
	it.body = big
	if w := weigh("k", it); w < 64<<10 {
		t.Fatalf("weigh = %d, want the capacity counted", w)
	}
}
