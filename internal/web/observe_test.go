package web

import (
	"bytes"
	"net/http"
	"testing"
)

// boundedWriter keeps the status, the headers and MaxObserveBody bytes of
// the body, and takes the rest without keeping it.
func TestBoundedWriter(t *testing.T) {
	w := &boundedWriter{header: http.Header{}}
	w.Header().Set("ETag", `"x"`)
	w.WriteHeader(http.StatusPartialContent)
	w.WriteHeader(http.StatusOK)
	big := bytes.Repeat([]byte("a"), MaxObserveBody+100)
	for range 3 {
		if n, err := w.Write(big); n != len(big) || err != nil {
			t.Fatalf("write %d %v", n, err)
		}
	}
	if w.code != http.StatusPartialContent || w.body.Len() != MaxObserveBody || w.Header().Get("ETag") != `"x"` {
		t.Fatalf("code %d, body %d", w.code, w.body.Len())
	}
}
