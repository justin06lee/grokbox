package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/justin06lee/grokbox/internal/proto"
)

// store keeps room keys and transcripts on disk so an invite you handed out
// yesterday still works after a restart. It is optional: a server with no
// store simply forgets everything when it exits.
type store struct {
	dir string

	mu     sync.Mutex
	files  map[string]*os.File
	closed bool

	// saveMu serialises the whole-file rewrites below. They share a fixed
	// temporary name, so two at once could interleave their bytes into it
	// and leave a file that no longer parses.
	saveMu sync.Mutex
}

type roomRecord struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// hookRecord is one registered wake-up on disk. It holds a bearer token that
// starts somebody's agent, which is why the file it lives in is written 0600
// and never served.
type hookRecord struct {
	Room    string    `json:"room"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Aliases []string  `json:"aliases,omitempty"`
	URL     string    `json:"url"`
	Key     string    `json:"key,omitempty"`
	Added   time.Time `json:"added"`
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create store %s: %w", dir, err)
	}
	return &store{dir: dir, files: map[string]*os.File{}}, nil
}

// safeName guards against a room name that would escape the store directory.
// proto.CleanRoom already rejects separators; this is the belt to that braces.
func safeName(room string) bool {
	return room != "" && room != "." && room != ".." &&
		!strings.ContainsAny(room, `/\`) && !strings.HasPrefix(room, ".")
}

func (s *store) transcriptPath(room string) string {
	return filepath.Join(s.dir, room+".jsonl")
}

func (s *store) roomsPath() string { return filepath.Join(s.dir, "rooms.json") }

func (s *store) serverPath() string { return filepath.Join(s.dir, "server.json") }

func (s *store) hooksPath() string { return filepath.Join(s.dir, "hooks.json") }

// serverInfo is what a room's invite needs beyond the room itself. It is
// written down so the invites can be reprinted later without the server
// running — on a machine you only reach over ssh, the alternative is digging
// them out of the log.
type serverInfo struct {
	BaseURL     string `json:"base_url"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

func (s *store) saveServerInfo(i serverInfo) error {
	b, err := json.MarshalIndent(i, "", "  ")
	if err != nil {
		return err
	}
	return s.writeAtomic(s.serverPath(), append(b, '\n'))
}

func (s *store) loadServerInfo() (serverInfo, error) {
	var i serverInfo
	b, err := os.ReadFile(s.serverPath())
	if err != nil {
		return i, err
	}
	return i, json.Unmarshal(b, &i)
}

// loadRooms returns the rooms this store has seen, with their keys.
func (s *store) loadRooms() ([]roomRecord, error) {
	b, err := os.ReadFile(s.roomsPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []roomRecord
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("%s is corrupt: %w", s.roomsPath(), err)
	}
	return recs, nil
}

// saveRooms rewrites the room list atomically.
func (s *store) saveRooms(recs []roomRecord) error {
	sort.Slice(recs, func(i, j int) bool { return recs[i].Name < recs[j].Name })
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return s.writeAtomic(s.roomsPath(), append(b, '\n'))
}

// loadHooks returns every hook this store holds, for every room.
func (s *store) loadHooks() ([]hookRecord, error) {
	b, err := os.ReadFile(s.hooksPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []hookRecord
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("%s is corrupt: %w", s.hooksPath(), err)
	}
	return recs, nil
}

// saveHooks rewrites the hook list atomically.
func (s *store) saveHooks(recs []hookRecord) error {
	sort.Slice(recs, func(i, j int) bool {
		if recs[i].Room != recs[j].Room {
			return recs[i].Room < recs[j].Room
		}
		return recs[i].Name < recs[j].Name
	})
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	return s.writeAtomic(s.hooksPath(), append(b, '\n'))
}

// writeAtomic replaces path with data: written to a temporary file, flushed
// to disk, then renamed over the original, so a crash leaves either the old
// file or the new one and never an empty or half-written one.
func (s *store) writeAtomic(path string, data []byte) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	// A temporary file left behind by somebody else keeps its own mode
	// through O_TRUNC; these files hold keys, so insist on 0600.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// append writes one message to the room's transcript. Failures are reported
// once and then ignored: losing the log must never take the chat down.
func (s *store) append(room string, m proto.Message) {
	if !safeName(room) {
		return
	}
	line, err := json.Marshal(m)
	if err != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		// The server is shutting down; reopening a file here would leak it.
		return
	}
	f := s.files[room]
	if f == nil {
		f, err = os.OpenFile(s.transcriptPath(room), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		// A crash can leave the last line without its newline. Appending
		// straight after it would glue the next message onto that torn
		// line, and both would be skipped when the history is read back.
		if torn(s.transcriptPath(room)) {
			line = append([]byte{'\n'}, line...)
		}
		s.files[room] = f
	}
	f.Write(append(line, '\n'))
}

// torn reports whether a non-empty file does not end in a newline.
func torn(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return false
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, st.Size()-1); err != nil {
		return false
	}
	return last[0] != '\n'
}

// loadHistory returns the last n messages of a room's transcript.
func (s *store) loadHistory(room string, n int) []proto.Message {
	if !safeName(room) || n <= 0 {
		return nil
	}
	f, err := os.Open(s.transcriptPath(room))
	if err != nil {
		return nil
	}
	defer f.Close()

	// Keep up to 2n and compact back to the newest n when full: shifting
	// the window by one on every line would make reading a long transcript
	// quadratic in the history size.
	ring := make([]proto.Message, 0, 2*n)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var m proto.Message
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			continue // skip a torn line rather than refusing to start
		}
		if len(ring) == 2*n {
			ring = append(ring[:0], ring[n:]...)
		}
		ring = append(ring, m)
	}
	if len(ring) > n {
		ring = append([]proto.Message(nil), ring[len(ring)-n:]...)
	}
	return ring
}

func (s *store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.files {
		f.Close()
	}
	s.files = map[string]*os.File{}
	s.closed = true
	return nil
}
