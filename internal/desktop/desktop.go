// Package desktop is the machine's own surface: raising a notification,
// and quoting a command line for the shell or for AppleScript.
//
// It exists because grokbox has two front ends — the CLI and the desktop
// app — and both need to put a notification on screen. The rules for doing
// that are per-platform and fiddly enough that a second copy would drift.
package desktop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// showTimeout bounds one notification. Every helper here is expected to
// return in a moment (the Windows one deliberately lingers seven seconds), but
// notify-send waiting on a D-Bus daemon that never answers would otherwise
// hold up whatever raised it — in the CLI, the room's whole stream.
const showTimeout = 20 * time.Second

func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, name, args...)
}

// Notification is one thing to tell the person, in the terms every platform
// agrees on. Anything richer belongs to the app, which has a bundle and can
// use the real notification APIs.
type Notification struct {
	Title    string   // app name, shown in bold
	Subtitle string   // who and where, on macOS and Linux
	Body     string   // what was said
	Group    string   // replaces the previous notification with the same group
	Silent   bool     // no sound
	Exec     []string // run this when clicked, where the platform can
}

// Show puts the notification on screen. It reports an error when the desktop
// has no way to show one — the caller decides whether that is worth stopping
// for; in practice it means printing the line instead.
func Show(n Notification) error {
	if n.Title == "" {
		n.Title = "grokbox"
	}
	ctx, cancel := context.WithTimeout(context.Background(), showTimeout)
	defer cancel()
	switch runtime.GOOS {
	case "darwin":
		return showMac(ctx, n)
	case "windows":
		return showWindows(ctx, n)
	default:
		return showUnix(ctx, n)
	}
}

// showMac prefers terminal-notifier when it is installed, because a
// notification you can click to open the room is worth more than one you
// cannot. Otherwise osascript, which every Mac has.
func showMac(ctx context.Context, n Notification) error {
	if tn, err := exec.LookPath("terminal-notifier"); err == nil {
		args := []string{"-title", n.Title, "-subtitle", n.Subtitle, "-message", n.Body}
		if n.Group != "" {
			args = append(args, "-group", n.Group)
		}
		if len(n.Exec) > 0 {
			args = append(args, "-execute", ShellJoin(n.Exec))
		}
		if !n.Silent {
			args = append(args, "-sound", "Ping")
		}
		return command(ctx, tn, args...).Run()
	}

	sound := ""
	if !n.Silent {
		sound = " sound name \"Ping\""
	}
	osa := fmt.Sprintf("display notification %s with title %s subtitle %s%s",
		AppleString(n.Body), AppleString(n.Title), AppleString(n.Subtitle), sound)
	return command(ctx, "osascript", "-e", osa).Run()
}

func showUnix(ctx context.Context, n Notification) error {
	send, err := exec.LookPath("notify-send")
	if err != nil {
		return err
	}
	return command(ctx, send, unixArgs(n)...).Run()
}

// unixArgs ends the options before the text: a summary or body that starts
// with a dash — a name like "-u critical", a message like "--icon=…" — is
// something somebody in the room typed, and must not be read as a flag.
func unixArgs(n Notification) []string {
	return []string{"-a", n.Title, "--", n.Subtitle, n.Body}
}

func showWindows(ctx context.Context, n Notification) error {
	ps, err := exec.LookPath("powershell")
	if err != nil {
		return err
	}
	// The toast APIs need a module nobody has by default; a balloon from the
	// notification area needs nothing and shows up in the same place.
	script := `[reflection.assembly]::LoadWithPartialName("System.Windows.Forms") > $null
$n = New-Object System.Windows.Forms.NotifyIcon
$n.Icon = [System.Drawing.SystemIcons]::Information
$n.BalloonTipTitle = $env:GROKBOX_NOTE_TITLE
$n.BalloonTipText = $env:GROKBOX_NOTE_BODY
$n.Visible = $true
$n.ShowBalloonTip(6000)
Start-Sleep -Seconds 7`
	// The words go in through the environment, never into the script. A
	// PowerShell string literal has more closing quotes than the ASCII one —
	// the typographic ’ ‘ ‚ ‛ end it too — so quoting text that anyone in the
	// room could have typed is one missed character from running it.
	cmd := command(ctx, ps, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), windowsEnv(n)...)
	return cmd.Run()
}

func windowsEnv(n Notification) []string {
	return []string{"GROKBOX_NOTE_TITLE=" + n.Subtitle, "GROKBOX_NOTE_BODY=" + n.Body}
}

// ------------------------------------------------------------------ quoting

// ShellQuote wraps a string so a POSIX shell reads it back unchanged.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ShellJoin renders an argv as one shell command line.
func ShellJoin(argv []string) string {
	out := make([]string, len(argv))
	for i, a := range argv {
		out[i] = ShellQuote(a)
	}
	return strings.Join(out, " ")
}

// AppleString renders an AppleScript string literal.
func AppleString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
