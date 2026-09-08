package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/justin06lee/grokbox/internal/proto"
)

// A stream that stops saying anything is a dead connection, however open the
// socket looks. Stream must give up on it so Follow can reconnect, rather
// than sit on it until the kernel notices — which can take most of an hour.
func TestStreamGivesUpOnASilentServer(t *testing.T) {
	old := streamQuiet
	streamQuiet = 200 * time.Millisecond
	t.Cleanup(func() { streamQuiet = old })

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush()
		<-r.Context().Done() // say nothing, ever
	}))
	defer ts.Close()

	c := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k"}, "alice")
	c.SetToken("lounge~x")

	done := make(chan error, 1)
	go func() {
		done <- c.Stream(context.Background(), func(proto.Message) error { return nil })
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errQuiet) {
			t.Fatalf("Stream returned %v, want errQuiet", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream sat on a silent connection")
	}
}
