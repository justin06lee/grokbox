package main

import (
	"errors"
	"strings"
	"testing"
)

func TestResetAvatarClearsPhotoAndPreservesRoomSettings(t *testing.T) {
	t.Setenv("GROKBOX_HOME", t.TempDir())
	m := NewManager()
	m.prefs = Prefs{Rooms: map[string]RoomPrefs{
		"room": {Photo: "uploaded.png", Shape: "hex", Color: "red", Nickname: "Team", Quiet: true},
	}}
	a := &API{m: m}
	if err := a.SetAvatar("room", "", ""); err != nil {
		t.Fatal(err)
	}
	want := RoomPrefs{Nickname: "Team", Quiet: true}
	if got := loadPrefs().Rooms["room"]; got != want {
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
