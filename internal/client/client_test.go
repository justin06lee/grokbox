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

func TestPinnedClientAcceptsOnlyThePinnedCertificate(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()
	ctx := context.Background()

	good := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k",
		Fingerprint: proto.Fingerprint(ts.Certificate().Raw)}, "alice")
	if _, err := good.Health(ctx); err != nil {
		t.Fatalf("pinned to the right certificate, Health failed: %v", err)
	}

	wrong := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k",
		Fingerprint: proto.Fingerprint([]byte("some other certificate"))}, "alice")
	if _, err := wrong.Health(ctx); err == nil {
		t.Fatal("pinned to another certificate, the client still talked to the server")
	}

	// No pin: the self-signed certificate is not trusted by system roots.
	unpinned := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k"}, "alice")
	if _, err := unpinned.Health(ctx); err == nil {
		t.Fatal("with no pin, the client accepted a self-signed certificate")
	}
}

func TestPinnedClientRefusesPlainHTTP(t *testing.T) {
	hit := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	c := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k",
		Fingerprint: proto.Fingerprint([]byte("cert"))}, "alice")
	if _, err := c.Join(context.Background()); err == nil {
		t.Fatal("a pinned client joined over plain HTTP")
	}
	if hit {
		t.Fatal("a pinned client sent the room key to a plain-HTTP address")
	}
}

func TestClientRefusesARedirectOffHTTPS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a redirect from HTTPS to plain HTTP")
	}))
	defer plain.Close()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer ts.Close()
	c := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k",
		Fingerprint: proto.Fingerprint(ts.Certificate().Raw)}, "alice")
	c.SetToken("lounge~x")
	if _, err := c.Members(context.Background()); err == nil {
		t.Fatal("expected the downgrade to be refused")
	}
}

// An error from the caller's own function ends Follow: the message it failed
// on is already behind the cursor, so retrying would loop on nothing.
func TestFollowStopsOnACallbackError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: {\"seq\":1,\"kind\":\"chat\",\"from\":\"bob\",\"text\":\"hi\"}\n\n"))
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer ts.Close()

	c := New(proto.Invite{Server: ts.URL, Room: "lounge", Key: "k"}, "alice")
	c.SetToken("lounge~x")
	boom := errors.New("disk full")
	done := make(chan error, 1)
	go func() {
		done <- c.Follow(context.Background(), func(proto.Message) error { return boom }, nil)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("Follow returned %v, want the callback's error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Follow kept going after its callback failed")
	}
}
