package sde

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// fakeAPI serves a release index like sde.evetech.net: latest/ redirects
// to the release, tables redirect to blobs, and every blob is gzipped
// whatever the client asked for.
func fakeAPI(t *testing.T, blobs map[string]string) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tranquility/latest/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tranquility/20261118T112246Z/", http.StatusFound)
	})
	mux.HandleFunc("GET /tranquility/20261118T112246Z/", func(w http.ResponseWriter, r *http.Request) {
		table := func(name string) string {
			u := srv.URL + "/tranquility/20261118T112246Z/" + name
			return fmt.Sprintf(`%q: {"version": "v-%s", "jsonl": {"url": %q, "recordSchemaUrl": %q}}`,
				name, name, u+".jsonl", u+".schema.json")
		}
		fmt.Fprintf(w, `{"release": "20261118T112246Z", "buildNumber": 3714173, "releaseDate": "2026-11-18T11:22:46Z", "tables": {%s, %s, %s}}`,
			table("types"), table("factions"), table("broken"))
	})
	mux.HandleFunc("GET /tranquility/20261118T112246Z/{file}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/blobs/"+r.PathValue("file"), http.StatusFound)
	})
	mux.HandleFunc("GET /blobs/{file}", func(w http.ResponseWriter, r *http.Request) {
		body, ok := blobs[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write([]byte(body))
		zw.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(buf.Bytes())
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestClient(t *testing.T) {
	srv := fakeAPI(t, map[string]string{
		"types.schema.json": `{"type": "object", "x-sde-key": "typeID"}`,
		"types.jsonl": `{"typeID": 34, "name": {"en": "Tritanium"}}` + "\n" +
			`{"typeID": 22456, "published": true}` + "\n" + `{"typeID": 34}`,
		"factions.schema.json": `{"type": "object", "x-sde-key": "factionID"}`,
		"factions.jsonl":       `{"factionID": 500001, "corporationID": 1000035}` + "\n",
		"broken.schema.json":   `{"type": "object", "x-sde-key": "brokenID"}`,
		"broken.jsonl":         `{"brokenID": 1}` + "\n" + `{"_key": 2}` + "\n",
	})
	// Ask for identity like a client that sets its own Accept-Encoding:
	// the blobs still come gzipped.
	hc := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	for _, c := range []*Client{
		{BaseURL: srv.URL + "/tranquility/"},
		{BaseURL: srv.URL + "/tranquility", HTTP: hc},
	} {
		ctx := context.Background()
		r, err := c.Release(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		want := Info{Release: "20261118T112246Z", BuildNumber: 3714173, ReleaseDate: "2026-11-18T11:22:46Z"}
		if r.Info != want {
			t.Fatalf("info = %+v, want %+v", r.Info, want)
		}
		if r2, err := c.Release(ctx, "20261118T112246Z"); err != nil || r2.Info != want {
			t.Fatalf("release by name = %+v, %v", r2, err)
		}

		ids, err := c.IDs(ctx, r, "types")
		if err != nil || !slices.Equal(ids, []int64{34, 22456}) {
			t.Fatalf("types = %v, %v", ids, err)
		}
		ids, err = c.IDs(ctx, r, "factions")
		if err != nil || !slices.Equal(ids, []int64{500001}) {
			t.Fatalf("factions = %v, %v", ids, err)
		}
		if _, err := c.IDs(ctx, r, "broken"); err == nil || !strings.Contains(err.Error(), "line 2: no brokenID") {
			t.Fatalf("record without its key: err = %v", err)
		}
		if _, err := c.IDs(ctx, r, "missing"); err == nil {
			t.Fatal("missing table accepted")
		}
	}
	if _, err := (&Client{BaseURL: srv.URL + "/nope/"}).Release(context.Background(), ""); err == nil {
		t.Fatal("missing release accepted")
	}
}
