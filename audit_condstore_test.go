package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
)

func TestCondStoreSyncCheckpointsAndExpunges(t *testing.T) {
	const base = 9223372036854775809
	const next = base + 3
	const label = "INBOX"
	s := testStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for uid := uint32(1); uid <= 3; uid++ {
		if err := insertHeader(tx, &Msg{MessageID: fmt.Sprintf("sync-%d@example", uid)}, label, uid); err != nil {
			t.Fatal(err)
		}
	}
	if err := setLabelState(tx, label, 9, 3); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	type exchange struct{ request, response string }
	selectReply := func(count int, modSeq string) string {
		return fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY 9] generation\r\n* OK [UIDNEXT 4] next\r\n* OK [%s] modseq\r\n", count, modSeq)
	}
	delta := fmt.Sprintf("* 1 FETCH (UID 1 FLAGS (\\Seen \\Flagged) MODSEQ (%d))\r\n* 2 FETCH (UID 2 FLAGS () MODSEQ (%d))\r\n", uint64(next-1), uint64(next))
	changedSince := fmt.Sprintf("CHANGEDSINCE %d", uint64(base))
	script := []exchange{
		{"SELECT INBOX (CONDSTORE)", selectReply(3, fmt.Sprintf("HIGHESTMODSEQ %d", uint64(base)))},
		{"UID SEARCH ALL", "* SEARCH 1 2 3\r\n"},
		{"UID SEARCH UNSEEN", "* SEARCH 1 2 3\r\n"},
		{"UID SEARCH FLAGGED", "* SEARCH\r\n"},
		{"SELECT INBOX (CONDSTORE)", selectReply(2, fmt.Sprintf("HIGHESTMODSEQ %d", uint64(next)))},
		{"UID SEARCH ALL", "* SEARCH 1 2\r\n"},
		{changedSince, delta},
		{"SELECT INBOX (CONDSTORE)", selectReply(2, fmt.Sprintf("HIGHESTMODSEQ %d", uint64(next)))},
		{"UID SEARCH ALL", "* SEARCH 1 2\r\n"},
		{changedSince, delta},
		{"SELECT INBOX (CONDSTORE)", selectReply(2, "NOMODSEQ")},
		{"UID SEARCH ALL", "* SEARCH 1 2\r\n"},
		{"UID SEARCH UNSEEN", "* SEARCH 2\r\n"},
		{"UID SEARCH FLAGGED", "* SEARCH 1\r\n"},
	}

	client, server := net.Pipe()
	defer client.Close()
	done := make(chan error, 1)
	go func() {
		defer server.Close()
		server.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(server, "* PREAUTH [CAPABILITY IMAP4rev1 CONDSTORE] Test server\r\n"); err != nil {
			done <- err
			return
		}
		reader := bufio.NewReader(server)
		for _, step := range script {
			line, err := reader.ReadString('\n')
			if err != nil {
				done <- err
				return
			}
			tag, cmd, _ := strings.Cut(line, " ")
			if !strings.Contains(cmd, step.request) {
				done <- fmt.Errorf("command %q, expected %q", cmd, step.request)
				return
			}
			if _, err := fmt.Fprintf(server, "%s%s OK completed\r\n", step.response, tag); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	cl := imapclient.New(client, nil)
	defer cl.Close()
	if err := cl.WaitGreeting(); err != nil {
		t.Fatal(err)
	}
	ss := &session{cl: cl}
	sync := func(want uint64) {
		t.Helper()
		if err := s.syncLabel(ss, label, func(int) {}); err != nil {
			select {
			case serverErr := <-done:
				t.Fatalf("sync: %v; server: %v", err, serverErr)
			default:
				t.Fatal(err)
			}
		}
		_, _, checkpoint, err := s.syncState(label)
		if err != nil || checkpoint != want {
			t.Fatalf("checkpoint = %d, want %d: %v", checkpoint, want, err)
		}
	}
	sync(base)
	if err := s.setFlag(2, "\\Seen", true); err != nil {
		t.Fatal(err)
	}
	sync(base)
	if count(s, `SELECT count(*) FROM message_labels WHERE uid=3`) != 0 {
		t.Fatal("incremental reconciliation left an expunged UID cached")
	}
	m, err := s.Get(1)
	if err != nil || !m.Read || !m.Flagged {
		t.Fatalf("incremental flags: %+v, %v", m, err)
	}
	m, err = s.Get(2)
	if err != nil || !m.Read {
		t.Fatalf("pending local flag was replaced: %+v, %v", m, err)
	}

	if _, err := s.db.Exec(`DELETE FROM pending_flags`); err != nil {
		t.Fatal(err)
	}
	sync(next)
	m, err = s.Get(2)
	if err != nil || m.Read {
		t.Fatalf("previously skipped delta did not replay: %+v, %v", m, err)
	}
	sync(0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
