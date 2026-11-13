package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const textPlain = "text/plain; charset=utf-8"

// Shared header values. net/http only reads them, so one slice can back
// every response.
var (
	hvStar      = []string{"*"}
	hvTextPlain = []string{textPlain}
	hvNoStore   = []string{"no-store"}
	hvAllow     = []string{"GET, HEAD, OPTIONS"}
	hvMaxAgeDay = []string{"86400"}
)

// headers describes a response. Nil fields are not sent.
type headers struct {
	contentType   []string
	contentLength []string
	etag          []string
	cacheControl  []string
}

func cacheControl(d time.Duration, extra string) []string {
	v := "public, max-age=" + strconv.FormatInt(int64(d/time.Second), 10)
	if extra != "" {
		v += ", " + extra
	}
	return []string{v}
}

// send writes a response. For a 200 with an ETag that the client already
// has, it answers 304 without a body.
func send(w http.ResponseWriter, r *http.Request, status int, hs headers, body []byte) int {
	h := w.Header()
	h["Access-Control-Allow-Origin"] = hvStar
	h["Access-Control-Expose-Headers"] = hvStar
	if hs.cacheControl != nil {
		h["Cache-Control"] = hs.cacheControl
	}
	if hs.etag != nil {
		h["Etag"] = hs.etag
		if status == http.StatusOK && etagMatch(r.Header["If-None-Match"], hs.etag[0]) {
			w.WriteHeader(http.StatusNotModified)
			return http.StatusNotModified
		}
	}
	if hs.contentType != nil && len(body) > 0 {
		h["Content-Type"] = hs.contentType
	}
	if hs.contentLength != nil {
		h["Content-Length"] = hs.contentLength
	} else {
		h["Content-Length"] = []string{strconv.Itoa(len(body))}
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead && len(body) > 0 {
		w.Write(body)
	}
	return status
}

// etagMatch implements the weak comparison of If-None-Match.
func etagMatch(values []string, etag string) bool {
	for _, v := range values {
		for v != "" {
			var tok string
			tok, v, _ = strings.Cut(v, ",")
			tok = strings.TrimSpace(tok)
			if tok == "*" {
				return true
			}
			tok = strings.TrimPrefix(tok, "W/")
			if tok == etag {
				return true
			}
		}
	}
	return false
}
