package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin06lee/grokbox/internal/client"
	"github.com/justin06lee/grokbox/internal/proto"
)

// pngBytes is enough of a PNG for content sniffing to call it one.
func pngBytes(tail string) []byte {
	return append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), tail...)
}

// deadServer is an address nothing listens on, so a client pointed at it
// fails at once instead of reaching the network.
const deadServer = "http://127.0.0.1:1"

// listRoom puts a room on deadServer in the manager the way adopt would,
// without starting its stream.
func listRoom(m *Manager, room string) *Room {
	r := &Room{ID: roomID(deadServer, room), Server: deadServer, Room: room, Name: "me", cancel: func() {},
		cl: client.New(proto.Invite{Server: deadServer, Room: room, Key: "k"}, "me")}
	m.mu.Lock()
	m.rooms = append(m.rooms, r)
	m.mu.Unlock()
	return r
}

func TestResetAvatarClearsPhotoAndPreservesRoomSettings(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	r := listRoom(m, "room")
	m.prefs = Prefs{Rooms: map[string]RoomPrefs{
		r.ID: {Photo: "uploaded.png", Shape: "hex", Color: "red", Nickname: "Team", Quiet: true},
	}}
	a := &API{m: m}
	if err := a.SetAvatar(r.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	want := RoomPrefs{Nickname: "Team", Quiet: true}
	if got := loadPrefs().Rooms[r.ID]; got != want {
		t.Fatalf("saved reset = %+v, want %+v", got, want)
	}
}

func TestNotificationsWhyExplainsTheRefusal(t *testing.T) {
	if got := notificationsWhy(true, nil); got != "" {
		t.Fatalf("a granted request has nothing to explain, got %q", got)
	}
	got := notificationsWhy(false, errors.New("Notifications are not allowed for this application"))
	if !strings.Contains(got, "signed") {
		t.Fatalf("an unsigned build should be told to sign, got %q", got)
	}
	if got := notificationsWhy(false, nil); !strings.Contains(got, "System Settings") {
		t.Fatalf("a denial by the person should point at System Settings, got %q", got)
	}
}

func TestAvatarAndNicknameAreChecked(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	id := listRoom(m, "room").ID
	a := &API{m: m}
	if err := a.SetAvatar(id, "constructor", ""); err == nil {
		t.Fatal("an unknown shape was accepted")
	}
	if err := a.SetAvatar(id, "hex", "__proto__"); err == nil {
		t.Fatal("an unknown colour was accepted")
	}
	if err := a.SetProfileAvatar("bogus", ""); err == nil {
		t.Fatal("an unknown profile shape was accepted")
	}
	if err := a.SetAvatar(id, "hex", "black"); err != nil {
		t.Fatalf("a real shape and colour were refused: %v", err)
	}
	if err := a.SetNickname(id, "two\nlines"); err == nil {
		t.Fatal("a nickname with a line break was accepted")
	}
	if err := a.SetNickname(id, "  Team  "); err != nil || m.prefsFor(id).Nickname != "Team" {
		t.Fatalf("nickname = %q, %v", m.prefsFor(id).Nickname, err)
	}
}

func TestEditingALeftRoomDoesNotBringItsPrefsBack(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	a := &API{m: m}
	if err := a.SetNickname("gone", "Team"); err == nil {
		t.Fatal("editing a room this machine is not in succeeded")
	}
	if _, ok := loadPrefs().Rooms["gone"]; ok {
		t.Fatal("prefs were written for a room nobody is in")
	}
}

func TestLeaveIsNotUndoneByALateSave(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	r := listRoom(m, "lounge")
	m.save(r)
	if cfg, _ := client.LoadConfig(); len(cfg.Profiles) != 1 {
		t.Fatalf("saved %d profiles, want 1", len(cfg.Profiles))
	}
	if err := m.Leave(r.ID); err != nil {
		t.Fatal(err)
	}
	// A message or a token change that was already in flight when Leave ran.
	m.save(r)
	if cfg, _ := client.LoadConfig(); len(cfg.Profiles) != 0 {
		t.Fatalf("a left room was written back: %+v", cfg.Profiles)
	}
}

func TestAdoptedRoomCanBeLeftAtOnce(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	defer m.Shutdown()
	r := m.adopt(client.Profile{Server: deadServer, Room: "lounge", Key: "k", Name: "me"}, nil, nil)
	if r.cancel == nil {
		t.Fatal("a listed room has no way to stop its stream")
	}
	if err := m.Leave(r.ID); err != nil {
		t.Fatal(err)
	}
	if m.find(r.ID) != nil {
		t.Fatal("the room is still listed")
	}
}

func TestJoiningARoomAlreadyHeldDoesNotJoinAgain(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	listRoom(m, "lounge")
	code := proto.Invite{Server: deadServer, Room: "lounge", Key: "k"}.String()
	// Nothing listens at deadServer: had Join tried the network, it would fail.
	v, err := m.Join(code, "someone-else")
	if err != nil {
		t.Fatalf("joining a held room: %v", err)
	}
	if v.ID != deadServer+"/lounge" {
		t.Fatalf("got room %q", v.ID)
	}
}

func TestValidLogin(t *testing.T) {
	for _, ok := range []string{"octocat", "a", "Justin06lee", "some-one", strings.Repeat("a", 39)} {
		if !validLogin(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-lead", "a/b", "../x", "a.png?x=", "a b", "a%2f", strings.Repeat("a", 40), "évé"} {
		if validLogin(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	m := &Manager{}
	if err := m.fetchPhoto("x/../y"); err == nil {
		t.Fatal("fetchPhoto took a login that is not one")
	}
}

func TestPhotosMustBePicturesOfAReasonableSize(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	if _, err := keepPhoto([]byte("<html><script>alert(1)</script>"), "x.png"); err == nil {
		t.Fatal("HTML was kept as a picture")
	}
	if _, err := keepPhoto(pngBytes(strings.Repeat("x", maxPhoto)), "x.png"); err == nil {
		t.Fatal("an oversized picture was kept")
	}
	big := filepath.Join(t.TempDir(), "big.png")
	if err := os.WriteFile(big, pngBytes(strings.Repeat("x", maxPhoto+10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := adoptPhoto(big, "room"); err == nil {
		t.Fatal("an oversized upload was adopted")
	}
	name, err := keepPhoto(pngBytes("ok"), "../../escape.png")
	if err != nil || name != "escape.png" {
		t.Fatalf("keepPhoto = %q, %v", name, err)
	}
	if st, err := os.Stat(filepath.Join(mediaDir(), name)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("kept picture: %v %v", st, err)
	}
}

func TestDataURLNoticesAReplacedPicture(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	if _, err := keepPhoto(pngBytes("first"), "p.png"); err != nil {
		t.Fatal(err)
	}
	first := dataURL("p.png")
	if !strings.HasPrefix(first, "data:image/png;base64,") {
		t.Fatalf("dataURL = %.40q", first)
	}
	if again := dataURL("p.png"); again != first {
		t.Fatal("the same picture encoded differently")
	}
	if _, err := keepPhoto(pngBytes("second, longer"), "p.png"); err != nil {
		t.Fatal(err)
	}
	if dataURL("p.png") == first {
		t.Fatal("a replaced picture was served from the cache")
	}
}

func TestRoomPhotoNamesDoNotCollide(t *testing.T) {
	a, b := roomPhotoName("https://a.b/x"), roomPhotoName("https://a-b/x")
	if a == b {
		t.Fatalf("two rooms share the picture file %q", a)
	}
	if n := roomPhotoName("https://" + strings.Repeat("h", 500) + "/x"); len(n) > 120 {
		t.Fatalf("file name is %d bytes long", len(n))
	}
}

func TestLeftAndReplacedPicturesAreDeleted(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	r := listRoom(m, "lounge")
	kept := func(name string) bool {
		_, err := os.Stat(filepath.Join(mediaDir(), name))
		return err == nil
	}
	old, _ := keepPhoto(pngBytes("old"), "room-a.png")
	_ = m.editRoom(r.ID, func(p *RoomPrefs) { p.Photo = old })
	next, _ := keepPhoto(pngBytes("new"), "room-a.jpg")
	_ = m.editRoom(r.ID, func(p *RoomPrefs) { p.Photo = next })
	if kept(old) {
		t.Fatal("the replaced picture is still in media/")
	}
	if err := m.Leave(r.ID); err != nil {
		t.Fatal(err)
	}
	if kept(next) {
		t.Fatal("a left room's picture is still in media/")
	}
}

func TestStartupFetchLeavesAChosenLookAlone(t *testing.T) {
	cases := []struct {
		p    ProfilePrefs
		want bool
	}{
		{ProfilePrefs{}, true},
		{ProfilePrefs{Login: "x", Photo: fetchedPhoto}, true},
		{ProfilePrefs{Shape: "hex"}, false},
		{ProfilePrefs{Color: "red"}, false},
		{ProfilePrefs{Photo: "profile-upload.png"}, false},
	}
	for _, c := range cases {
		if got := wantsFetchedPhoto(c.p); got != c.want {
			t.Errorf("wantsFetchedPhoto(%+v) = %v", c.p, got)
		}
	}
}

func TestPrefsAreWrittenWhole(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	p := Prefs{Rooms: map[string]RoomPrefs{"r": {Nickname: "n"}}}
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(prefsPath())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("app.json: %v %v", st, err)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(prefsPath()), "*.tmp"))
	if len(left) != 0 {
		t.Fatalf("temporary files left behind: %v", left)
	}
	b, _ := os.ReadFile(prefsPath())
	if !bytes.Contains(b, []byte(`"nickname": "n"`)) {
		t.Fatalf("app.json = %s", b)
	}
}
