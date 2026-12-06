package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfileRejectsOtherAccount(t *testing.T) {
	dir := t.TempDir()
	a := &App{dir: dir}
	if err := a.SaveConfig(Config{User: "first@example.test"}); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveConfig(Config{User: "other@example.test"}); err == nil {
		t.Fatal("another account was allowed to use the profile")
	}
	if err := bindCacheAccount(dir, Config{User: "other@example.test"}); err == nil {
		t.Fatal("another account was allowed to open the existing cache")
	}
	if got := a.config().User; got != "first@example.test" {
		t.Fatalf("account changed to %s", got)
	}
}

func TestMoveRejectsInvalidatedUIDs(t *testing.T) {
	f, s, a := mailbox(t)
	id := idOf(t, s, "m0@x")
	if _, err := s.db.Exec("UPDATE label_state SET uidvalidity=uidvalidity+1 WHERE label='INBOX'"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Move([]int64{id}, "INBOX", "News"); err == nil {
		t.Fatal("expected stale mailbox identifiers to be rejected")
	}
	if got := f.size("INBOX"); got != 3 {
		t.Fatalf("mailbox contains %d messages after rejected move", got)
	}
}

func TestExportsKeepOtherMessagesWithSameSubject(t *testing.T) {
	dir := t.TempDir()
	m := Msg{Subject: "Same subject", FromName: "Sender", HTML: "<p>First email</p>"}
	first, err := saveEmail(dir, dir, m, false)
	if err != nil {
		t.Fatal(err)
	}
	m.HTML = "<p>Second email</p>"
	second, err := saveEmail(dir, dir, m, false)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("second export overwrote the first")
	}
	b, err := os.ReadFile(first)
	if err != nil || !strings.Contains(string(b), "First email") {
		t.Fatalf("first export lost: %s, %v", b, err)
	}
	if name := safeName("AUX.txt"); name == "AUX.txt" || filepath.Ext(name) != ".txt" {
		t.Fatalf("invalid protected file name %q", name)
	}
	if name := safeName(strings.Repeat("a", 200) + ".txt"); filepath.Ext(name) != ".txt" {
		t.Fatalf("long filename lost its extension: %q", name)
	}
}
