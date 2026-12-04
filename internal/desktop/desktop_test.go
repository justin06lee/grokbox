package desktop

import (
	"strings"
	"testing"
)

// Text from the room must never be read by notify-send as one of its flags.
func TestUnixArgsEndOptionsBeforeTheText(t *testing.T) {
	args := unixArgs(Notification{Title: "grokbox", Subtitle: "--icon=/etc/x in lounge", Body: "-u critical"})
	dash := -1
	for i, a := range args {
		if a == "--" {
			dash = i
			break
		}
	}
	if dash < 0 {
		t.Fatalf("no -- in %q", args)
	}
	for _, a := range args[dash+1:] {
		if a == "-a" {
			t.Fatalf("an option came after --: %q", args)
		}
	}
	if args[len(args)-1] != "-u critical" {
		t.Fatalf("body is not the last argument: %q", args)
	}
}

// PowerShell closes a single-quoted string on ’ as well as ', so room text is
// passed by environment rather than spliced into the script.
func TestWindowsTextTravelsByEnvironment(t *testing.T) {
	evil := "x’; Start-Process calc; ’"
	env := windowsEnv(Notification{Subtitle: "bob in lounge", Body: evil})
	found := false
	for _, kv := range env {
		if kv == "GROKBOX_NOTE_BODY="+evil {
			found = true
		}
	}
	if !found {
		t.Fatalf("body not passed through the environment: %q", env)
	}
}

func TestShellQuoteRoundTripsQuotes(t *testing.T) {
	if got := ShellQuote("it's"); got != `'it'\''s'` {
		t.Errorf("ShellQuote = %s", got)
	}
	if got := AppleString(`a"b\c`); !strings.HasPrefix(got, `"`) || got != `"a\"b\\c"` {
		t.Errorf("AppleString = %s", got)
	}
}
