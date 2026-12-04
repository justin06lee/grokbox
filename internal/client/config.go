package client

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/justin06lee/grokbox/internal/proto"
)

// Profile is a room this machine has joined before, remembered so the next
// command does not need the invite code again.
type Profile struct {
	Server string `json:"server"`
	Room   string `json:"room"`
	Key    string `json:"key"`
	Name   string `json:"name"`
	// Fingerprint travels with the rest of the invite. Without it here, a
	// command that falls back to the saved room would quietly drop the pin
	// and verify the ordinary way instead.
	Fingerprint string    `json:"fingerprint,omitempty"`
	Token       string    `json:"token,omitempty"` // session, reused until it expires
	Seq         int64     `json:"seq,omitempty"`   // last message this machine read
	Used        time.Time `json:"used"`
}

// Invite rebuilds the invite code for a profile.
func (p Profile) Invite() proto.Invite {
	return proto.Invite{
		Server:      p.Server,
		Room:        p.Room,
		Key:         p.Key,
		Fingerprint: p.Fingerprint,
	}
}

// Config is the on-disk client state.
type Config struct {
	Profiles []Profile `json:"profiles"`
}

// UserDir is where grokbox keeps client state.
func UserDir() string {
	if d := os.Getenv("GROKBOX_HOME"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "grokbox")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".grokbox"
	}
	return filepath.Join(home, ".config", "grokbox")
}

// ConfigPath is the client state file. It holds room keys, so it is written
// with owner-only permissions.
func ConfigPath() string { return filepath.Join(UserDir(), "client.json") }

// LoadConfig reads saved profiles. A missing file is not an error.
func LoadConfig() (*Config, error) {
	b, err := os.ReadFile(ConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return &Config{}, nil // a corrupt cache is not worth failing over
	}
	return &c, nil
}

// Save writes the config back.
func (c *Config) Save() error {
	if err := os.MkdirAll(UserDir(), 0o700); err != nil {
		return err
	}
	sort.Slice(c.Profiles, func(i, j int) bool { return c.Profiles[i].Used.After(c.Profiles[j].Used) })
	if len(c.Profiles) > 20 {
		c.Profiles = c.Profiles[:20]
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(ConfigPath(), append(b, '\n'))
}

// writePrivate replaces a file atomically, readable by its owner only.
//
// The temporary file gets a name of its own: several grokbox commands may be
// saving at once — a notifier, a chat window, an agent's read loop — and two
// of them writing the same scratch file would rename a mix of both into
// place. Creating it fresh also means it is 0600 from its first byte, where
// os.WriteFile would keep the permissions of a stale one it found lying
// around.
func writePrivate(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	// On disk before the rename makes it the real file, or a crash can leave
	// an empty config where the keys used to be.
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// Remember records a successful join, replacing any earlier entry for the
// same server and room.
func (c *Config) Remember(p Profile) {
	p.Used = time.Now().UTC()
	p.Server = strings.TrimRight(p.Server, "/")
	for i, old := range c.Profiles {
		if old.Server == p.Server && old.Room == p.Room {
			c.Profiles[i] = p
			return
		}
	}
	c.Profiles = append(c.Profiles, p)
}

// Latest returns the most recently used profile, optionally restricted to one
// room. It returns nil when nothing matches.
func (c *Config) Latest(room string) *Profile {
	sort.Slice(c.Profiles, func(i, j int) bool { return c.Profiles[i].Used.After(c.Profiles[j].Used) })
	for i := range c.Profiles {
		if room == "" || c.Profiles[i].Room == room {
			return &c.Profiles[i]
		}
	}
	return nil
}
