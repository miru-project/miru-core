package network

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The limit is on silence, not on the length of the whole transfer.
func TestOpenStreamStallTimeout(t *testing.T) {
	Init()
	old := streamStallTimeout
	streamStallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { streamStallTimeout = old })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 8 {
			io.WriteString(w, "x")
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
		if r.URL.Path == "/stall" {
			<-r.Context().Done()
		}
	}))
	defer server.Close()

	read := func(path string) (string, error) {
		res, err := OpenStream(context.Background(), server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return string(b), err
	}
	if b, err := read("/slow"); err != nil || len(b) != 8 {
		t.Errorf("slow transfer = %q, %v, want it to finish", b, err)
	}
	if _, err := read("/stall"); err == nil || !strings.Contains(err.Error(), "no data received") {
		t.Errorf("stalled transfer error = %v", err)
	}
}
