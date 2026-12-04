package client

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func TestSaveIsPrivateAndAtomic(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GROKBOX_HOME", dir)

	// A stale scratch file left world-readable by an older version must not
	// lend its permissions to the next save.
	if err := os.WriteFile(ConfigPath()+".tmp", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := &Config{}
			c.Remember(Profile{Server: "https://x", Room: fmt.Sprintf("r%d", i), Key: "secret"})
			if err := c.Save(); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()

	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Profiles) != 1 {
		t.Fatalf("concurrent saves left a mixed file: %+v", c.Profiles)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(ConfigPath())
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("client.json is %v, want 0600", st.Mode().Perm())
		}
	}
	left, _ := filepath.Glob(filepath.Join(dir, "client.json.*.tmp"))
	if len(left) != 0 {
		t.Fatalf("scratch files left behind: %v", left)
	}
}
