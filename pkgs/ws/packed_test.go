package main

import (
	"compress/gzip"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// A page is packed for a browser that takes it so, and plain otherwise;
// the session page has the screen in a block of its own, with the mark
// shown while it is not followed.
func TestWritePacked(t *testing.T) {
	page := strings.Repeat("a line of a session's screen\n", 600)
	for _, packed := range []bool{true, false} {
		req := httptest.NewRequest("GET", "/row?k=x", nil)
		if packed {
			req.Header.Set("Accept-Encoding", "gzip, br")
		}
		rw := httptest.NewRecorder()
		writePacked(rw, req, func(out io.Writer) { _, _ = io.WriteString(out, page) })
		body := rw.Body.String()
		if packed {
			if rw.Header().Get("Content-Encoding") != "gzip" || rw.Body.Len() > len(page)/5 {
				t.Fatalf("not packed: %d bytes, %q", rw.Body.Len(), rw.Header().Get("Content-Encoding"))
			}
			z, err := gzip.NewReader(rw.Body)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(z)
			body = string(b)
		}
		if body != page {
			t.Fatalf("packed %v: the page came out changed", packed)
		}
	}
	var b strings.Builder
	if err := phonePage.Execute(&b, phoneData{Row: &phoneRow{Screen: "the screen"}}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<div id="scr" data-live="always">`, `<div class="box term">the screen</div>`, `<div id="paused" hidden>`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}
