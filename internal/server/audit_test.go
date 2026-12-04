package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/justin06lee/grokbox/internal/proto"
)

func quiet(string, ...any) {}

func postJSON(t *testing.T, url, token string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func joinHTTP(t *testing.T, base, room, key, name string) proto.JoinResponse {
	t.Helper()
	resp := postJSON(t, base+"/v1/join", "", proto.JoinRequest{Room: room, Key: key, Name: name})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("join %s: %d", name, resp.StatusCode)
	}
	var jr proto.JoinResponse
	if err := json.NewDecoder(resp.Body).Decode(&jr); err != nil {
		t.Fatal(err)
	}
	return jr
}

func TestReclaimingASeatInAFullRoom(t *testing.T) {
	r := newRoom("lounge", "k", 50, nil)
	var first string
	for i := 0; i < proto.MaxRoomMember; i++ {
		tok, _, _, _, err := r.Join(fmt.Sprintf("m%d", i), "")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = tok
		}
	}
	if _, _, _, _, err := r.Join("newcomer", ""); err != errRoomFull {
		t.Fatalf("a 65th member got in: %v", err)
	}
	if _, _, _, _, err := r.Join("m0", first); err != nil {
		t.Fatalf("a member coming back to their own seat in a full room was refused: %v", err)
	}
}

func TestKeyCheck(t *testing.T) {
	r := newRoom("lounge", "open-sesame", 10, nil)
	for key, want := range map[string]bool{"open-sesame": true, "open-sesam": false, "": false, "open-sesame!": false} {
		if got := r.checkKey(key); got != want {
			t.Errorf("checkKey(%q) = %v", key, got)
		}
	}
}

func TestSeedResumesFromTheHighestSequence(t *testing.T) {
	r := newRoom("lounge", "k", 10, nil)
	r.seed([]proto.Message{{Seq: 1}, {Seq: 3}, {Seq: 2}})
	if seq := r.post(proto.KindChat, "a", "hi"); seq != 4 {
		t.Fatalf("after a transcript written out of order the next message got seq %d, want 4", seq)
	}
	msgs, _ := r.Since(0)
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Seq <= msgs[i-1].Seq {
			t.Fatalf("history is out of order: %+v", msgs)
		}
	}
}

func TestHistoryIsTrimmedToItsLimit(t *testing.T) {
	r := newRoom("lounge", "k", 5, nil)
	for i := 0; i < 50; i++ {
		r.post(proto.KindChat, "a", "x")
	}
	msgs, seq := r.Since(0)
	if len(msgs) != 5 || msgs[0].Seq != 46 || seq != 50 {
		t.Fatalf("got %d messages from %d, seq %d", len(msgs), msgs[0].Seq, seq)
	}
}

func TestLoadHistoryKeepsTheNewest(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i := 1; i <= 23; i++ {
		st.append("lounge", proto.Message{Seq: int64(i)})
	}
	got := st.loadHistory("lounge", 4)
	if len(got) != 4 || got[0].Seq != 20 || got[3].Seq != 23 {
		t.Fatalf("got %+v", got)
	}
}

func TestAppendAfterATornLine(t *testing.T) {
	dir := t.TempDir()
	// A crash mid-write left half a line behind.
	if err := os.WriteFile(filepath.Join(dir, "lounge.jsonl"), []byte(`{"seq":1}`+"\n"+`{"seq":2,"te`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, _ := openStore(dir)
	st.append("lounge", proto.Message{Seq: 3, Text: "after the crash"})
	st.Close()
	got := st.loadHistory("lounge", 10)
	if len(got) != 2 || got[1].Seq != 3 {
		t.Fatalf("the first message after a torn line was lost: %+v", got)
	}
}

func TestStoreIgnoresAppendsAfterClose(t *testing.T) {
	st, _ := openStore(t.TempDir())
	st.append("lounge", proto.Message{Seq: 1})
	st.Close()
	st.append("lounge", proto.Message{Seq: 2})
	if len(st.files) != 0 {
		t.Fatal("a transcript was reopened after the store closed")
	}
}

func TestConcurrentSavesLeaveARoomListThatParses(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{StoreDir: dir, Open: true, Logf: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := s.createRoom(fmt.Sprintf("room-%02d", i), "k"); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	recs, err := s.store.loadRooms()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 40 {
		t.Fatalf("rooms.json holds %d rooms, want 40", len(recs))
	}
}

func TestOpenServerLimitsNewRooms(t *testing.T) {
	s, err := New(Config{Open: true, Logf: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	resp := postJSON(t, ts.URL+"/v1/join", "", proto.JoinRequest{Room: "big", Key: strings.Repeat("k", proto.MaxKeyLen+1), Name: "a"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a room was created with an oversized key: %d", resp.StatusCode)
	}

	for i := 0; i < maxOpenRooms; i++ {
		if _, err := s.createRoom(fmt.Sprintf("r%d", i), "k"); err != nil {
			t.Fatal(err)
		}
	}
	resp = postJSON(t, ts.URL+"/v1/join", "", proto.JoinRequest{Room: "one-too-many", Key: "k", Name: "a"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("room %d was created: %d", maxOpenRooms+1, resp.StatusCode)
	}
	// Existing rooms still answer.
	joinHTTP(t, ts.URL, "r0", "k", "a")
}

func TestHugeWaitDoesNotOverflow(t *testing.T) {
	s, err := New(Config{Rooms: []RoomSpec{{Name: "lounge", Key: "k"}}, Idle: 2 * time.Second, Logf: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	jr := joinHTTP(t, ts.URL, "lounge", "k", "a")

	start := time.Now()
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/v1/messages?since=%d&wait=9223372036854775807", ts.URL, jr.Seq), nil)
	req.Header.Set("Authorization", "Bearer "+jr.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	// Capped at half of --idle, so the member is not reaped mid-wait.
	if d := time.Since(start); d < 500*time.Millisecond || d > 1900*time.Millisecond {
		t.Fatalf("the long poll took %v", d)
	}
}

func TestStreamResumesFromLastEventID(t *testing.T) {
	s, err := New(Config{Rooms: []RoomSpec{{Name: "lounge", Key: "k"}}, Logf: quiet})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	jr := joinHTTP(t, ts.URL, "lounge", "k", "a")
	s.room("lounge").post(proto.KindChat, "a", "already seen")
	seen := s.room("lounge").seq

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/stream?since=0&token="+jr.Token, nil)
	req.Header.Set("Last-Event-ID", fmt.Sprint(seen))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s.room("lounge").post(proto.KindChat, "a", "new")

	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var m proto.Message
		_ = json.Unmarshal([]byte(data), &m)
		if m.Text != "new" {
			t.Fatalf("a reconnecting stream replayed %q", m.Text)
		}
		return
	}
	t.Fatal("the stream ended without the new message")
}

func TestRunEndsStreamsPromptlyOnShutdown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	s, err := New(Config{Addr: addr, Rooms: []RoomSpec{{Name: "lounge", Key: "k"}}, Logf: quiet})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	base := "http://" + addr
	var jr proto.JoinResponse
	for i := 0; ; i++ {
		resp, err := http.Post(base+"/v1/join", "application/json",
			strings.NewReader(`{"room":"lounge","key":"k","name":"a"}`))
		if err == nil {
			json.NewDecoder(resp.Body).Decode(&jr)
			resp.Body.Close()
			break
		}
		if i > 50 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	resp, err := http.Get(base + "/v1/stream?token=" + jr.Token)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	start := time.Now()
	cancel()
	<-done
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("shutdown waited %v for an open stream", d)
	}
}

func TestIsGloballyRoutable(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8":              true,
		"2606:4700:4700::1111": true,
		"64:ff9b::808:808":     true, // NAT64 of a public address
		"127.0.0.1":            false,
		"::ffff:127.0.0.1":     false,
		"::ffff:10.0.0.1":      false,
		"10.1.2.3":             false,
		"100.64.0.1":           false,
		"169.254.169.254":      false,
		"0.1.2.3":              false,
		"198.18.0.1":           false,
		"192.0.2.1":            false,
		"240.0.0.1":            false,
		"255.255.255.255":      false,
		"::1":                  false,
		"::7f00:1":             false, // IPv4-compatible loopback
		"fd00::1":              false,
		"fe80::1":              false,
		"fec0::1":              false,
		"64:ff9b::7f00:1":      false, // NAT64 wrapping loopback
		"64:ff9b::a9fe:a9fe":   false, // NAT64 wrapping the metadata address
		"64:ff9b:1::1":         false,
		"2002:7f00:1::1":       false, // 6to4 wrapping loopback
		"2002:808:808::1":      true,
		"2001:db8::1":          false,
	} {
		if got := isGloballyRoutable(net.ParseIP(ip)); got != want {
			t.Errorf("isGloballyRoutable(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestHookListingShowsOthersOnlyTheHost(t *testing.T) {
	h := newHooks(context.Background(), time.Second, false, nil, quiet)
	secret := "https://hooks.example.com/services/T000/B000/s3cr3t?token=abc"
	if _, err := h.add("lounge", "bob", secret, "k", nil); err != nil {
		t.Fatal(err)
	}
	if got := h.list("lounge", "alice")[0].URL; got != "https://hooks.example.com" {
		t.Errorf("another member was shown %q", got)
	}
	if got := h.list("lounge", "Bob")[0].URL; got != secret {
		t.Errorf("the owner was shown %q", got)
	}
}

func TestHookErrorsDoNotCarryThePath(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := newHooks(ctx, time.Second, false, nil, quiet)
	err := h.attempt("http://127.0.0.1:1/automations/s3cr3t?token=abc", "", []byte("{}"))
	if err == nil {
		t.Fatal("a loopback hook was called")
	}
	if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "token=") {
		t.Fatalf("the error spells out the secret part of the URL: %v", err)
	}
}

func TestHookClientIgnoresProxies(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	if tr := hookClient(false).Transport.(*http.Transport); tr.Proxy != nil {
		t.Fatal("the hook client would go through a proxy, past the private-address check")
	}
}

func TestPrintableFlattensAFarEndsAnswer(t *testing.T) {
	if got := printable([]byte("bad\nkey\x1b[31m\xff")); got != "bad key[31m" {
		t.Fatalf("got %q", got)
	}
}

func TestHookBodyKeepsTheNewestMention(t *testing.T) {
	var msgs []proto.Message
	for i := 0; i < hookBatch; i++ {
		msgs = append(msgs, proto.Message{Kind: proto.KindChat, From: "alice", Text: fmt.Sprintf("line %d %s", i, strings.Repeat("é", 300))})
	}
	msgs[len(msgs)-1].Text = "@bob the newest one"
	body := hookBody("bob", "lounge", msgs)
	if len(body) > hookBodyMax || !utf8.ValidString(body) {
		t.Fatalf("body is %d bytes, valid UTF-8 %v", len(body), utf8.ValidString(body))
	}
	if !strings.Contains(body, "@bob the newest one") || !strings.Contains(body, "grokbox read --json") {
		t.Fatalf("the newest mention or the instructions were cut:\n%s", body)
	}

	// One line too long on its own is cut short on a character boundary.
	long := []proto.Message{{Kind: proto.KindChat, From: "alice", Text: "@bob " + strings.Repeat("日", 3000)}}
	body = hookBody("bob", "lounge", long)
	if len(body) > hookBodyMax || !utf8.ValidString(body) || !strings.Contains(body, "@bob") || !strings.Contains(body, "grokbox send") {
		t.Fatalf("an oversized line was not cut cleanly (%d bytes)", len(body))
	}
}
