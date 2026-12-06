package main

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestMessageIDMigrationReservesDeletedThreadRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v4.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(strings.Replace(strings.Replace(schema, " PRIMARY KEY AUTOINCREMENT", " PRIMARY KEY", 1), ", modseq TEXT NOT NULL DEFAULT '0'", "", 1) + `
		INSERT INTO messages(id,message_id,from_name,from_addr,to_addrs,subject,date,size,thread)
		VALUES(1,'reply@x','Sender','sender@x','','Reply',10,10,3);
		INSERT INTO message_labels VALUES(1,'INBOX',7);
		INSERT INTO pending_flags VALUES(1,'\Seen',1);
		INSERT INTO bodies VALUES(1,X'0000');
		INSERT INTO fts(rowid,subject) VALUES(1,'Reply');
		PRAGMA user_version=4;`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()

	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := insertHeader(tx, &Msg{MessageID: "new@x"}, "INBOX", 8); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	id := idOf(t, s, "new@x")
	if id <= 3 {
		t.Fatalf("new ID %d reused the old ID range", id)
	}
	for _, table := range []string{"bodies", "pending_flags", "fts"} {
		if n := count(s, "SELECT count(*) FROM "+table+" WHERE rowid=1"); n != 1 {
			t.Fatalf("migration lost %s for the old message", table)
		}
	}
	if thread, err := s.Thread(1); err != nil || len(thread) != 1 {
		t.Fatalf("old conversation contains the new message: %v, %v", thread, err)
	}
}

func TestGroupedDateCursorSkipsOlderMembersAndSurvivesPrune(t *testing.T) {
	s := testStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range pageSize + 3 {
		msg := &Msg{MessageID: fmt.Sprintf("msg-%d@x", i), Date: 50}
		if i == pageSize+2 {
			msg.InReplyTo = "msg-0@x"
		}
		label := "keep"
		if i == pageSize {
			label = "drop"
		}
		if err := insertHeader(tx, msg, label, uint32(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	q := Query{Sort: "date:desc", Threads: true}
	first, err := s.List(q)
	if err != nil || len(first) != pageSize {
		t.Fatalf("first page: %d, %v", len(first), err)
	}
	if n := first[0].Count; n != 2 {
		t.Fatalf("grouped count = %d, want 2", n)
	}
	if err := s.prune([]string{"keep"}); err != nil {
		t.Fatal(err)
	}
	q.BeforeDate, q.BeforeID = first[pageSize-1].Date, first[pageSize-1].ID
	second, err := s.List(q)
	if err != nil || len(second) != 2 || second[0].ID <= second[1].ID || second[1].ID == 1 {
		t.Fatalf("second page: %+v, %v", second, err)
	}
}

func TestFlagBatchRollsBackForMissingMessage(t *testing.T) {
	s := testStore(t)
	if _, err := s.db.Exec(`INSERT INTO messages(id,message_id,from_name,from_addr,to_addrs,subject,date,size,thread)
		VALUES(1,'one@x','','','','',0,0,1), (2,'two@x','','','','',0,0,2)`); err != nil {
		t.Fatal(err)
	}
	if err := s.setFlags([]int64{1, 3}, "\\Seen", true); err == nil {
		t.Fatal("missing message did not fail the batch")
	}
	if n := count(s, `SELECT sum(read) FROM messages`); n != 0 {
		t.Fatalf("failed batch set %d flags", n)
	}
	if err := s.setFlags([]int64{1, 2, 2}, "\\Seen", true); err != nil {
		t.Fatal(err)
	}
	if n := count(s, `SELECT count(*) FROM pending_flags WHERE value=1`); n != 2 {
		t.Fatalf("queued %d flags, want 2", n)
	}
}

func TestSettingsKeepCurrentPasswordCipher(t *testing.T) {
	dir := t.TempDir()
	c := Config{User: "user@example.com", Password: "first password"}
	if err := saveStoredConfig(dir, &c); err != nil {
		t.Fatal(err)
	}
	cipher := c.passwordCipher
	c.Density = "compact"
	if err := saveStoredConfig(dir, &c); err != nil {
		t.Fatal(err)
	}
	if cipher == "" || c.passwordCipher != cipher {
		t.Fatal("appearance change replaced the encrypted password")
	}

	c.Password = "second password"
	if err := saveStoredConfig(dir, &c); err != nil {
		t.Fatal(err)
	}
	if c.passwordCipher == cipher {
		t.Fatal("password change kept the old ciphertext")
	}
	if loaded, err := loadConfig(dir, false); err != nil || loaded.Password != c.Password {
		t.Fatalf("updated password did not reload: %v", err)
	}
}

func TestMultiSortCursorMatchesFilteredList(t *testing.T) {
	s := testStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range pageSize + 25 {
		msg := &Msg{
			MessageID: fmt.Sprintf("sorted-%d@x", i),
			FromName:  []string{"ALPHA", "alpha", "Beta"}[i%3],
			FromAddr:  "sender@x",
			Subject:   []string{"sorted", "SORTED"}[i%2],
			Date:      int64(i % 4),
			Flagged:   i%7 == 0,
			Read:      i%5 == 0,
		}
		if err := insertHeader(tx, msg, "Inbox", uint32(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	q := Query{Label: "Inbox", Sender: "sender@x", Search: "sorted", Sort: "sender:asc,unread:desc,star:asc,subject:desc,date:asc", Limit: pageSize + 25}
	all, err := s.List(q)
	if err != nil || len(all) != pageSize+25 {
		t.Fatalf("full list: %d, %v", len(all), err)
	}
	cursor := all[pageSize-1]
	if _, err := s.db.Exec(`DELETE FROM message_labels WHERE message_id=?`, cursor.ID); err != nil {
		t.Fatal(err)
	}
	q.After, q.Limit = &cursor, 0
	next, err := s.List(q)
	if err != nil || len(next) != 25 {
		t.Fatalf("second page: %d, %v", len(next), err)
	}
	for i, row := range next {
		if want := all[i+pageSize].ID; row.ID != want {
			t.Fatalf("row %d has ID %d, want %d", i, row.ID, want)
		}
	}
}

func TestNewerStoreIsPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf(`CREATE TABLE future(id INTEGER); INSERT INTO future VALUES(42); PRAGMA user_version=%d;`, schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if store, err := openStore(path); err == nil {
		store.db.Close()
		t.Fatal("opened a cache with an unsupported schema version")
	}
	var id int
	if err := db.QueryRow(`SELECT id FROM future`).Scan(&id); err != nil || id != 42 {
		t.Fatalf("newer cache changed: id=%d, err=%v", id, err)
	}
}
