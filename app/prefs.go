package main

// The app's own state — the things the window remembers that the protocol has
// no opinion about: what a room's avatar looks like, what you have renamed it
// to on this machine, whether it may interrupt you, and your own picture.
//
// It is a separate file from client.json on purpose. client.json holds room
// keys and session tokens and is shared with the CLI; a colour picker has no
// business writing to it, and a corrupt app.json must not cost you a room.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/justin06lee/grokbox/internal/client"
)

// RoomPrefs is how one room looks and behaves in this window.
type RoomPrefs struct {
	Shape    string `json:"shape,omitempty"`    // one of avatarShapes; empty means derive it from the name
	Color    string `json:"color,omitempty"`    // one of avatarColors; empty means derive it
	Photo    string `json:"photo,omitempty"`    // a file in the config dir, used instead of the shape
	Nickname string `json:"nickname,omitempty"` // what to call it here, when two rooms share a name
	Hidden   bool   `json:"hidden,omitempty"`   // out of the sidebar, still connected
	// Quiet is the notifications toggle inverted, so that the zero value — a
	// room nobody has touched the settings of — is one that may interrupt you.
	Quiet bool `json:"quiet,omitempty"`
}

// title is what the room is called in this window: the nickname when one
// has been given, else the room's own name.
func (rp RoomPrefs) title(room string) string {
	if rp.Nickname != "" {
		return rp.Nickname
	}
	return room
}

// ProfilePrefs is you.
type ProfilePrefs struct {
	// Login is the GitHub account whose picture this is. Grok Bot signs in
	// through GitHub and keeps the picture's URL inside an encrypted store, so
	// rather than prising that open we fetch the same public avatar the same
	// account has on GitHub.
	Login string `json:"login,omitempty"`
	Photo string `json:"photo,omitempty"` // a file in the config dir
	Shape string `json:"shape,omitempty"`
	Color string `json:"color,omitempty"`
}

// Prefs is the whole of app.json.
type Prefs struct {
	Profile ProfilePrefs         `json:"profile"`
	Rooms   map[string]RoomPrefs `json:"rooms,omitempty"`
}

func prefsPath() string { return filepath.Join(client.UserDir(), "app.json") }

// mediaDir is where pictures the window shows are kept: fetched avatars and
// anything you picked off disk. Copying the file in rather than pointing at
// where you found it means the picture survives you tidying up your Downloads.
func mediaDir() string { return filepath.Join(client.UserDir(), "media") }

func loadPrefs() Prefs {
	var p Prefs
	b, err := os.ReadFile(prefsPath())
	if err == nil {
		// A broken app.json is worth ignoring, not reporting: it costs you a
		// colour, and the alternative is an app that will not start.
		_ = json.Unmarshal(b, &p)
	}
	if p.Rooms == nil {
		p.Rooms = map[string]RoomPrefs{}
	}
	return p
}

func (p Prefs) save() error {
	if err := os.MkdirAll(client.UserDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(prefsPath(), append(b, '\n'))
}

// writeFileAtomic replaces a file with owner-only contents in one step. The
// temporary file has a name of its own, so two writers of the same picture —
// the startup fetch and an upload — cannot interleave into one file, and it
// is synced before the rename so a crash leaves the old file or the new one,
// never an empty one that loadPrefs would read as no preferences at all.
func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// The shapes and colours avatar.js can draw. Anything else arriving from the
// window is refused rather than written into app.json.
var (
	avatarShapes = []string{"blob", "pebble", "squircle", "tablet", "wedge", "hex", "cloud", "teardrop"}
	avatarColors = []string{"white", "brown", "red", "orange", "yellow", "green", "cyan", "blue", "violet", "magenta", "gray", "black"}
)

// checkLook accepts one of the known shapes and colours, or empty for either.
func checkLook(shape, color string) error {
	if shape != "" && !slices.Contains(avatarShapes, shape) {
		return fmt.Errorf("there is no %q shape", shape)
	}
	if color != "" && !slices.Contains(avatarColors, color) {
		return fmt.Errorf("there is no %q colour", color)
	}
	return nil
}

// checkNickname is SetNickname's rule: short, and one printable line.
func checkNickname(nickname string) (string, error) {
	nickname = strings.TrimSpace(nickname)
	if len([]rune(nickname)) > 40 {
		return "", errors.New("that name is too long")
	}
	if strings.IndexFunc(nickname, unicode.IsControl) >= 0 {
		return "", errors.New("that name cannot contain line breaks or control characters")
	}
	return nickname, nil
}

// ------------------------------------------------------------- the manager

// prefsFor reads one room's preferences.
func (m *Manager) prefsFor(id string) RoomPrefs {
	m.prefsMu.Lock()
	defer m.prefsMu.Unlock()
	return m.prefs.Rooms[id]
}

// editRoom applies a change to one room's preferences and writes the file.
// The room has to be one this machine is in: an edit that lands after Leave —
// a file dialog left open while the room went — would otherwise bring back the
// preferences forgetPrefs just dropped.
func (m *Manager) editRoom(id string, edit func(*RoomPrefs)) error {
	if m.find(id) == nil {
		return errors.New("no such room")
	}
	m.prefsMu.Lock()
	if m.prefs.Rooms == nil {
		m.prefs.Rooms = map[string]RoomPrefs{}
	}
	rp := m.prefs.Rooms[id]
	old := rp.Photo
	edit(&rp)
	if rp == (RoomPrefs{}) {
		delete(m.prefs.Rooms, id)
	} else {
		m.prefs.Rooms[id] = rp
	}
	err := m.prefs.save()
	if err == nil {
		m.dropPhotoLocked(old)
	}
	m.prefsMu.Unlock()
	m.emit("grokbox:rooms", m.List())
	return err
}

// forgetPrefs drops a room's preferences when you leave it, so re-joining
// later does not silently inherit a nickname you no longer remember setting.
// Its picture goes with it, or media/ would keep every room ever left.
func (m *Manager) forgetPrefs(id string) {
	m.prefsMu.Lock()
	old := m.prefs.Rooms[id].Photo
	delete(m.prefs.Rooms, id)
	if m.prefs.save() == nil {
		m.dropPhotoLocked(old)
	}
	m.prefsMu.Unlock()
}

// dropPhotoLocked deletes a picture from media/ once nothing in app.json
// points at it any more. The caller holds prefsMu.
func (m *Manager) dropPhotoLocked(name string) {
	if name == "" || m.prefs.Profile.Photo == name {
		return
	}
	for _, rp := range m.prefs.Rooms {
		if rp.Photo == name {
			return
		}
	}
	_ = os.Remove(filepath.Join(mediaDir(), filepath.Base(name)))
	forgetDataURL(name)
}

// ------------------------------------------------------------------ you

// ProfileView is you, as the window draws you: a name, a picture if there is
// one, and the shape and colour to fall back on if there is not.
type ProfileView struct {
	Login string `json:"login"`
	Photo string `json:"photo"` // a data URL, or empty
	Shape string `json:"shape"`
	Color string `json:"color"`
}

func (m *Manager) profileView() ProfileView {
	m.prefsMu.Lock()
	p := m.prefs.Profile
	m.prefsMu.Unlock()
	return ProfileView{Login: p.Login, Photo: dataURL(p.Photo), Shape: p.Shape, Color: p.Color}
}

// dataURL reads a picture out of the media directory and inlines it. The
// window is served from an embedded file system with no route into the config
// directory, and an app that opened one would be an app that could be talked
// into serving any file on the disk.
//
// The room list goes to the window on every message that arrives, and every
// dressed room in it carries its picture, so the encoded picture is kept
// rather than read off disk and base64'd again for each line anybody says.
// It is keyed on the file's size and time as well as its name, so a picture
// replaced under the same name is read again.
func dataURL(name string) string {
	if name == "" {
		return ""
	}
	name = filepath.Base(name)
	path := filepath.Join(mediaDir(), name)
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 || st.Size() > maxPhoto {
		return ""
	}
	photoCache.Lock()
	c, ok := photoCache.m[path]
	photoCache.Unlock()
	if ok && c.size == st.Size() && c.mod.Equal(st.ModTime()) {
		return c.url
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return ""
	}
	mime := photoType(b)
	if mime == "" {
		return ""
	}
	u := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
	photoCache.Lock()
	if photoCache.m == nil {
		photoCache.m = map[string]cachedPhoto{}
	}
	photoCache.m[path] = cachedPhoto{size: st.Size(), mod: st.ModTime(), url: u}
	photoCache.Unlock()
	return u
}

type cachedPhoto struct {
	size int64
	mod  time.Time
	url  string
}

var photoCache struct {
	sync.Mutex
	m map[string]cachedPhoto
}

func forgetDataURL(name string) {
	photoCache.Lock()
	delete(photoCache.m, filepath.Join(mediaDir(), filepath.Base(name)))
	photoCache.Unlock()
}

// maxPhoto is the most a picture may weigh, uploaded or fetched.
const maxPhoto = 8 << 20

// photoType is the image type of a picture, by its contents, or "" when it is
// not one of the four kinds the window shows. The file dialog's filter is
// only advice on some desktops, and a name ending in .png proves nothing.
func photoType(b []byte) string {
	switch mime := http.DetectContentType(b); mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mime
	}
	return ""
}

// adoptPhoto copies a picture into the media directory under a stable name and
// returns that name. The size is checked before reading, so picking a
// multi-gigabyte file by mistake is an error rather than all of it in memory.
func adoptPhoto(src, as string) (string, error) {
	f, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPhoto+1))
	if err != nil {
		return "", err
	}
	return keepPhoto(b, as+strings.ToLower(filepath.Ext(src)))
}

func keepPhoto(b []byte, name string) (string, error) {
	if len(b) == 0 {
		return "", fmt.Errorf("that file is empty")
	}
	if len(b) > maxPhoto {
		return "", fmt.Errorf("that picture is over 8MB — try a smaller one")
	}
	if photoType(b) == "" {
		return "", fmt.Errorf("that is not a PNG, JPEG, GIF or WebP picture")
	}
	if err := os.MkdirAll(mediaDir(), 0o700); err != nil {
		return "", err
	}
	name = filepath.Base(name)
	if err := writeFileAtomic(filepath.Join(mediaDir(), name), b); err != nil {
		return "", err
	}
	forgetDataURL(name)
	return name, nil
}

// gitHubLogin is the account whose picture to use. You can say who you are,
// and if you have not, the machine usually already knows: `gh` is signed in,
// or git has a github.user set. Either beats making you type it.
func gitHubLogin() string {
	if out, err := run("gh", "api", "user", "--jq", ".login"); err == nil && validLogin(out) {
		return out
	}
	if out, err := run("git", "config", "--get", "github.user"); err == nil && validLogin(out) {
		return out
	}
	return ""
}

// run finds a command the way a shell would and reads one line out of it. An
// app launched from the Finder inherits almost no PATH, so the two places
// Homebrew puts things are searched by hand.
func run(name string, args ...string) (string, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"} {
			candidate := filepath.Join(dir, name)
			if _, statErr := os.Stat(candidate); statErr == nil {
				bin, err = candidate, nil
				break
			}
		}
	}
	if err != nil {
		return "", err
	}
	// A gh waiting on the network, or on a credential helper that wants a
	// terminal, must not hold the picture back forever.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

var photoOnce sync.Once

// fetchedPhoto is the name a picture fetched from GitHub is kept under.
// Uploads are kept under other names, so the fetch can tell the two apart.
const fetchedPhoto = "profile.png"

// findPhoto gets your picture once at startup, without holding up the window:
// whoever this machine is signed in to GitHub as, that account's avatar. It is
// the same picture Grok Bot shows, because Grok Bot signs in through GitHub —
// its own copy of the URL is sealed in an encrypted store, and reaching into
// that would mean handling session tokens to fetch a public image.
//
// It is a default, not an override: once you have picked a shape or uploaded
// a picture of your own, starting the app again leaves that choice alone.
func (m *Manager) findPhoto() {
	photoOnce.Do(func() {
		m.prefsMu.Lock()
		p := m.prefs.Profile
		m.prefsMu.Unlock()
		if wantsFetchedPhoto(p) {
			go m.fetchPhoto("")
		}
	})
}

// wantsFetchedPhoto is whether you have left your picture to GitHub: no
// shape or colour chosen, and no picture of your own uploaded.
func wantsFetchedPhoto(p ProfilePrefs) bool {
	return p.Shape == "" && p.Color == "" && (p.Photo == "" || p.Photo == fetchedPhoto)
}

// fetchPhoto resolves a login and downloads its avatar. An empty login means
// "work out who I am"; it gives up quietly, since a missing picture falls back
// to a coloured disc and is not worth an error in the window.
func (m *Manager) fetchPhoto(login string) error {
	if login != "" && !validLogin(login) {
		return fmt.Errorf("%q is not a GitHub username", login)
	}
	m.prefsMu.Lock()
	if login == "" {
		login = m.prefs.Profile.Login
	}
	m.prefsMu.Unlock()

	if login == "" || !validLogin(login) {
		if login = gitHubLogin(); login == "" {
			return fmt.Errorf("no GitHub account on this machine — say which one to use")
		}
	}

	resp, err := avatarClient.Get(avatarURL(login))
	if err != nil {
		return fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub has no picture for %q", login)
	}
	// One byte over the limit is read so that keepPhoto sees an oversized
	// picture as too big rather than as a truncated one that fits.
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPhoto+1))
	if err != nil {
		return err
	}
	name, err := keepPhoto(b, fetchedPhoto)
	if err != nil {
		return err
	}

	m.prefsMu.Lock()
	old := m.prefs.Profile.Photo
	m.prefs.Profile.Login = login
	m.prefs.Profile.Photo = name
	m.prefs.Profile.Shape, m.prefs.Profile.Color = "", ""
	err = m.prefs.save()
	if err == nil && old != name {
		m.dropPhotoLocked(old)
	}
	m.prefsMu.Unlock()
	if err != nil {
		return err
	}
	// Always tell the window: the file keeps its name when the picture
	// behind it changes, and the window may have asked before this landed.
	m.emit("grokbox:profile", m.profileView())
	return nil
}

// avatarClient fetches the picture. GitHub answers github.com/<you>.png with
// a redirect to its avatar host; a redirect anywhere that is not https is not
// followed.
var avatarClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("refusing a redirect away from https")
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func avatarURL(login string) string {
	return "https://github.com/" + login + ".png?size=256"
}

// validLogin keeps a login to what GitHub allows in one — up to 39 letters,
// digits and hyphens, not starting with a hyphen — so nothing from the window
// or from gh can steer the request somewhere else. A login that breaks it is
// refused rather than quietly stripped: stripping "a/b" to "ab" would fetch
// somebody else's face.
func validLogin(login string) bool {
	if login == "" || len(login) > 39 || login[0] == '-' {
		return false
	}
	for _, r := range login {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// editProfile applies a change to your own appearance and tells the window.
func (m *Manager) editProfile(edit func(*ProfilePrefs)) error {
	m.prefsMu.Lock()
	old := m.prefs.Profile.Photo
	edit(&m.prefs.Profile)
	err := m.prefs.save()
	if err == nil {
		m.dropPhotoLocked(old)
	}
	m.prefsMu.Unlock()
	m.emit("grokbox:profile", m.profileView())
	return err
}

// setProfilePhoto points you at a picture already in the media directory.
func (m *Manager) setProfilePhoto(name string) error {
	return m.editProfile(func(p *ProfilePrefs) {
		p.Photo, p.Shape, p.Color = name, "", ""
	})
}
