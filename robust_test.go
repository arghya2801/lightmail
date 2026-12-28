package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// wire counts commands sent, and with silent set swallows every answer while
// the connection stays up.
type wire struct {
	net.Conn
	silent *atomic.Bool
	sent   func([]byte)
}

func (w wire) Write(b []byte) (int, error) { w.sent(b); return w.Conn.Write(b) }

func (w wire) Read(b []byte) (int, error) {
	for {
		n, err := w.Conn.Read(b)
		if err != nil || !w.silent.Load() {
			return n, err
		}
	}
}

func wired(t *testing.T, f *fakeIMAP, sent func([]byte)) (*imapclient.Client, *atomic.Bool) {
	c, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	silent := &atomic.Bool{}
	cl := imapclient.New(stallConn{wire{c, silent, sent}}, clientOpts)
	t.Cleanup(func() { cl.Close() })
	if err := cl.Login("me", "pw").Wait(); err != nil {
		t.Fatal(err)
	}
	return cl, silent
}

// TestDeadConnections: a server that goes quiet ends in an error rather than a
// hang, and a connection it closed while idle doesn't cost the next click.
func TestDeadConnections(t *testing.T) {
	defer func(d time.Duration) { stallTimeout = d }(stallTimeout)
	stallTimeout = 300 * time.Millisecond
	f, s, a := mailbox(t)
	cl, silent := wired(t, f, func([]byte) {})
	a.conn, a.connUsed = &session{cl: cl}, time.Now().Unix()
	silent.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := a.Archive([]int64{idOf(t, s, "m0@x")}, "INBOX")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("archive succeeded with no answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("archive still waiting for a silent server")
	}

	if err := a.imap(func(ss *session) error { return ss.open("INBOX") }); err != nil {
		t.Fatal(err)
	}
	a.conn.cl.Close()
	<-a.conn.cl.Closed()
	if _, err := a.Archive([]int64{idOf(t, s, "m1@x")}, "INBOX"); err != nil {
		t.Errorf("archive on a connection the server had closed: %v", err)
	}
}

// TestFirstSyncResumes: a first sync cut off partway continues where it stopped.
func TestFirstSyncResumes(t *testing.T) {
	defer func(b int) { batch = b }(batch)
	batch = 2
	f := newFakeIMAP(t)
	for i := 0; i < 5; i++ {
		f.add("News", i)
	}
	s := testStore(t)
	ss := &session{cl: f.dial()}
	if err := s.syncLabel(ss, "News", func(int) { ss.cl.Close() }); err == nil {
		t.Fatal("the cut went unnoticed")
	}
	if _, last := s.labelState("News"); last != 2 {
		t.Fatalf("resumes after UID %d, want 2", last)
	}
	got := 0
	if err := s.syncLabel(&session{cl: f.dial()}, "News", func(n int) { got = n }); err != nil || got != 3 {
		t.Fatalf("second try fetched %d (want 3): %v", got, err)
	}
	if n := listed(s, "News"); n != 5 {
		t.Errorf("%d messages, want 5", n)
	}
}

func TestFlagsPushedTogether(t *testing.T) {
	f, s, a := mailbox(t)
	stores := 0
	a.dial = func() (*imapclient.Client, error) {
		cl, _ := wired(t, f, func(b []byte) { stores += bytes.Count(b, []byte("UID STORE")) })
		return cl, nil
	}
	ids := []int64{idOf(t, s, "m0@x"), idOf(t, s, "m1@x"), idOf(t, s, "m2@x")}
	s.setFlags(ids, `\Seen`, true)
	s.setFlags(ids[:1], `\Flagged`, true)
	a.pushFlags()
	if got := fmt.Sprint(f.flags("INBOX")); got != `[[\Flagged \Seen] [\Seen] [\Seen]]` {
		t.Errorf("server flags: %s", got)
	}
	if stores != 2 || count(s, `SELECT count(*) FROM pending_flags`) != 0 {
		t.Errorf("%d STORE commands (want 2), %d changes left", stores, count(s, `SELECT count(*) FROM pending_flags`))
	}
}

// TestQuietSyncStopsEarly: when the server's counters say nothing changed, a
// sync ends after opening the folder.
func TestQuietSyncStopsEarly(t *testing.T) {
	_, s, _ := mailbox(t)
	if _, err := s.db.Exec(`UPDATE label_state SET modseq='7' WHERE label='INBOX'`); err != nil {
		t.Fatal(err)
	}
	var validity uint32
	s.db.QueryRow(`SELECT uidvalidity FROM label_state WHERE label='INBOX'`).Scan(&validity)
	for _, tc := range []struct {
		exists, commands int
	}{{3, 1}, {2, 2}} {
		client, server := net.Pipe()
		commands := 0
		go func() {
			fmt.Fprint(server, "* PREAUTH [CAPABILITY IMAP4rev1 CONDSTORE] Test server\r\n")
			b := make([]byte, 4096)
			for {
				n, err := server.Read(b)
				if err != nil {
					return
				}
				commands++
				tag, cmd, _ := strings.Cut(string(b[:n]), " ")
				reply := "* SEARCH 1 2\r\n"
				if strings.HasPrefix(cmd, "SELECT") {
					reply = fmt.Sprintf("* %d EXISTS\r\n* OK [UIDVALIDITY %d] x\r\n* OK [UIDNEXT 4] x\r\n* OK [HIGHESTMODSEQ 7] x\r\n", tc.exists, validity)
				}
				fmt.Fprintf(server, "%s%s OK done\r\n", reply, tag)
			}
		}()
		s.db.Exec(`UPDATE messages SET has_attachment=0`)
		cl := imapclient.New(client, nil)
		err := s.syncLabel(&session{cl: cl}, "INBOX", func(int) {})
		cl.Close()
		if err != nil || commands != tc.commands || listed(s, "INBOX") != tc.exists {
			t.Errorf("%d on the server: %d commands (want %d), %d listed: %v", tc.exists, commands, tc.commands, listed(s, "INBOX"), err)
		}
	}
}

func TestPrefetchOnlyNewest(t *testing.T) {
	s := testStore(t)
	tx, _ := s.db.Begin()
	for i := 1; i <= prefetchInbox+50; i++ {
		if err := insertHeader(tx, &Msg{MessageID: fmt.Sprint(i, "@x"), Date: int64(i), Size: 1000}, "INBOX", uint32(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`INSERT INTO bodies SELECT id, x'00' FROM messages WHERE date>50`)
	if uids, err := s.missingBodies("INBOX", prefetchInbox); err != nil || len(uids) != 0 {
		t.Errorf("%d older bodies queued: %v", len(uids), err)
	}
	s.db.Exec(`DELETE FROM bodies WHERE id=(SELECT id FROM messages WHERE date=100)`)
	if uids, _ := s.missingBodies("INBOX", prefetchInbox); !slices.Equal(uids, []imap.UID{100}) {
		t.Errorf("missing %v, want [100]", uids)
	}
}

func TestPrefetchShown(t *testing.T) {
	f, s, a := mailbox(t)
	ids := []int64{idOf(t, s, "m2@x"), idOf(t, s, "m0@x")}
	a.prefetch(ids, "INBOX", a.prefetching.Add(1)-1) // replaced before it started
	if n := count(s, `SELECT count(*) FROM bodies`); n != 0 {
		t.Errorf("a replaced call downloaded %d", n)
	}
	fetches := 0
	a.dial = func() (*imapclient.Client, error) {
		cl, _ := wired(t, f, func(b []byte) { fetches += bytes.Count(b, []byte("UID FETCH")) })
		return cl, nil
	}
	a.prefetch(ids, "INBOX", a.prefetching.Load())
	if left, err := s.missingShown([]int64{ids[0], idOf(t, s, "m1@x"), ids[1]}, "INBOX"); err != nil || len(left) != 1 || left[0].uid != 2 || fetches != 1 {
		t.Errorf("still missing %v after %d requests (want 1): %v", left, fetches, err)
	}
	for _, id := range ids {
		if m, _ := s.Get(id); m.Read {
			t.Error("prefetching marked a message read")
		}
	}
}

func TestIdleConnectionReplaced(t *testing.T) {
	f, _, a := mailbox(t)
	dials := 0
	a.dial = func() (*imapclient.Client, error) { dials++; return f.dial(), nil }
	noop := func(ss *session) error { return ss.cl.Noop().Wait() }
	for _, step := range []struct {
		idle  int64
		dials int
	}{{0, 1}, {30, 1}, {90, 2}, {0, 2}} {
		a.connUsed -= step.idle
		if err := a.imapWrite(noop); err != nil || dials != step.dials {
			t.Fatalf("after %d s idle: %d sign-ins, want %d: %v", step.idle, dials, step.dials, err)
		}
	}
}

// TestSyncFolder: launching syncs the Inbox alone; opening a folder syncs that
// one over the open connection, unless it's syncing already or no longer open.
func TestSyncFolder(t *testing.T) {
	f, s, a := mailbox(t)
	a.cfg.Password = "pw"
	f.add("INBOX", 10)
	f.add("News", 11)
	a.firstSync()
	if listed(s, "INBOX") != 4 || listed(s, "News") != 0 {
		t.Fatalf("launch: Inbox %d (want 4), News %d (want 0)", listed(s, "INBOX"), listed(s, "News"))
	}
	dials, searches := 0, 0
	a.dial = func() (*imapclient.Client, error) {
		dials++
		cl, _ := wired(t, f, func(b []byte) { searches += bytes.Count(b, []byte("SEARCH UID")) })
		return cl, nil
	}
	s.db.Exec(`UPDATE label_state SET modseq='1'`) // as after a finished sync on Gmail
	a.viewing.Store("INBOX")
	a.syncFolder("News")
	mu := a.labelLock("News")
	mu.Lock()
	a.viewing.Store("News")
	a.syncFolder("News")
	mu.Unlock()
	if n := listed(s, "News"); n != 0 {
		t.Fatalf("synced a folder that was busy or closed: %d", n)
	}
	a.syncFolder("News")
	s.db.Exec(`UPDATE label_state SET modseq='1'`)
	f.add("News", 12)
	a.syncFolder("News")
	if n := listed(s, "News"); n != 2 || dials != 1 || searches != 0 || a.status.Running || a.status.Count != 1 {
		t.Errorf("%d in News (want 2), %d sign-ins (want 1), %d listings (want 0), status %+v", n, dials, searches, a.status)
	}
}

func TestUndoTwiceAndMixedActions(t *testing.T) {
	f, s, a := mailbox(t)
	m0, m1 := idOf(t, s, "m0@x"), idOf(t, s, "m1@x")
	first, err := a.Move([]int64{m0}, "INBOX", "News")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Archive([]int64{m0}, "News")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Undo(second); err != nil {
		t.Fatal(err)
	}
	if err := a.Undo(first); err != nil {
		t.Fatalf("second undo of one message: %v", err)
	}
	if got := f.sizes("INBOX", "News"); got != "INBOX=3 News=0 " {
		t.Errorf("after both undos: %s", got)
	}

	if _, err := a.AddLabel([]int64{m0}, "News"); err != nil {
		t.Fatal(err)
	}
	if again, err := a.AddLabel([]int64{m0}, "News"); err != nil || len(again) != 0 {
		t.Errorf("relabelling reported %v %v, so undo would remove the label", again, err)
	}
	if _, err := a.Archive([]int64{m0}, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if moved, err := a.Archive([]int64{m0, m1}, ""); err != nil || len(moved) != 1 || moved[0].ID != m1 {
		t.Errorf("archiving results that are partly archived: %v %v", moved, err)
	}
}

// TestConversationWalkMatchesGrouping: sorted by date alone, conversations come
// from the date index; a sender filter matching everyone takes the general path.
func TestConversationWalkMatchesGrouping(t *testing.T) {
	s := testStore(t)
	s.setFolders([]Folder{{Name: "INBOX", Role: "inbox"}, {Name: "News"}, {Name: "Trash", Role: "trash"}})
	r := rand.New(rand.NewPCG(1, 2))
	tx, _ := s.db.Begin()
	for i := range 400 {
		m := &Msg{MessageID: fmt.Sprint(i, "@x"), FromAddr: "a@x", Date: int64(r.IntN(60)), Read: r.IntN(3) > 0, Flagged: r.IntN(9) == 0}
		if i > 0 && r.IntN(2) == 0 {
			m.InReplyTo = fmt.Sprint(r.IntN(i), "@x")
		}
		for _, l := range []string{"INBOX", "News", "Trash"}[r.IntN(3):] {
			if err := insertHeader(tx, m, l, uint32(i+1)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"INBOX", "News", "Trash", "", "None"} {
		for _, sort := range []string{"date:desc", "date:asc"} {
			q := Query{Label: label, Sort: sort, Threads: true}
			for page := range 2 {
				got, err := s.List(q)
				if err != nil {
					t.Fatal(err)
				}
				q.Sender = "a@x"
				want, err := s.List(q)
				if err != nil || !reflect.DeepEqual(got, want) || (label != "None" && page == 0 && len(got) < 20) {
					t.Fatalf("%q %s page %d: %d conversations, want %d: %v", label, sort, page, len(got), len(want), err)
				}
				q.Sender = ""
				if len(got) > 0 {
					q.After = &got[len(got)/2]
				}
			}
		}
	}
	folders, err := s.Folders()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		total := count(s, `SELECT count(*) FROM message_labels WHERE label=?`, f.Name)
		unread := count(s, `SELECT count(*) FROM message_labels l JOIN messages m ON m.id=l.message_id WHERE label=? AND m.read=0`, f.Name)
		if f.Total != total || f.Unread != unread || total == 0 {
			t.Errorf("%s: %d/%d, want %d/%d", f.Name, f.Unread, f.Total, unread, total)
		}
	}
	all, err := s.Senders("")
	if want := count(s, `SELECT count(*) FROM messages m WHERE `+live); err != nil || len(all) != 1 || all[0].Total != want {
		t.Errorf("senders %v, want %d messages: %v", all, want, err)
	}
}

func TestRefusedSnoozeIsForgotten(t *testing.T) {
	_, s, a := mailbox(t)
	s.db.Exec(`UPDATE folders SET name='Missing' WHERE role='all'`)
	if _, err := a.Snooze([]int64{idOf(t, s, "m0@x")}, time.Now().Unix()+3600); err == nil {
		t.Fatal("snoozed into a folder that isn't there")
	}
	if left := a.config().Snoozed; len(left) != 0 {
		t.Errorf("still scheduled: %v", left)
	}
}

func TestParseDamagedMail(t *testing.T) {
	part := func(headers, body string) string {
		return "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n" + headers + "\r\n\r\n" + body
	}
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG picture"))
	for _, c := range []struct{ name, raw, want string }{
		{"unknown charset", "Content-Type: text/plain; charset=x-made-up\r\n\r\nhello there", "hello there"},
		{"unknown encoding", "Content-Type: text/plain\r\nContent-Transfer-Encoding: x-odd\r\n\r\nhello there", "hello there"},
		{"unknown charset in a part", part("Content-Type: text/plain; charset=x-made-up", "hello there\r\n--b--\r\n"), "hello there"},
		{"Latin-1 without a charset", "Content-Type: text/html\r\n\r\n<p>Caf\xe9 au lait</p>", "Café au lait"},
		{"cut off mid-part", part("Content-Type: text/plain", "hello there"), "hello there"},
		{"cut off in the second part", part("Content-Type: text/plain", "hello there\r\n--b\r\nContent-Type: image/png; name=a.png\r\nContent-Transfer-Encoding: base64\r\n\r\niVBO"), "hello there"},
	} {
		if m, err := parseMsg([]byte(c.raw)); err != nil || !strings.Contains(m.HTML, c.want) || !strings.Contains(m.Text, c.want) {
			t.Errorf("%s: %+v %v", c.name, m, err)
		}
	}

	m, err := parseMsg([]byte(part("Content-Type: text/plain", "see picture\r\n--b\r\nContent-Type: image/png\r\nContent-ID: <p1>\r\nContent-Transfer-Encoding: base64\r\n\r\n"+png+"\r\n--b--\r\n")))
	if err != nil || !strings.Contains(rewrite(m.HTML, proxied, true), "data:image/png;base64,"+png) || strings.Contains(m.Text, png) {
		t.Errorf("image nothing refers to: %+v %v", m, err)
	}

	big := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 1<<20))
	m, err = parseMsg([]byte(part("Content-Type: text/html", strings.Repeat("<img src=cid:p1>", 500)+
		"\r\n--b\r\nContent-Type: image/png\r\nContent-ID: <p1>\r\nContent-Transfer-Encoding: base64\r\n\r\n"+big+"\r\n--b--\r\n")))
	if err != nil || len(m.HTML) > 70<<20 {
		t.Errorf("repeated image grew the message to %d MB: %v", len(m.HTML)>>20, err)
	}

	m, err = parseMsg([]byte(strings.Replace(part("Content-Type: text/x-amp-html", "<html amp4email></html>\r\n--b\r\nContent-Type: text/html\r\n\r\n<p>hi</p>\r\n--b--\r\n"), "mixed", "alternative", 1)))
	if err != nil || len(m.Attachments) != 0 || !strings.Contains(m.HTML, "<p>hi</p>") {
		t.Errorf("AMP part: %+v %v", m, err)
	}
}

func TestRewriteClosesSideDoors(t *testing.T) {
	out := rewrite(`<head><base href="https://x/"><link rel="preconnect" href="https://x"></head>`+
		`<picture><source srcset="https://x/s.webp"><img src="//x/a.png"></picture>`, func(u string) string { return "P(" + u + ")" }, true)
	if strings.Contains(out, "<base") || strings.Contains(out, "<link") || strings.Contains(out, "<source") || !strings.Contains(out, "P(https://x/a.png)") {
		t.Error(out)
	}
}

func TestSafeNameDisguises(t *testing.T) {
	for in, want := range map[string]string{
		"invoice\u202efdp.exe": "invoicefdp.exe",
		"COM¹.txt":             "_COM¹.txt",
	} {
		if got := safeName(in); got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMistypedAddressCanBeCorrected(t *testing.T) {
	a := &App{dir: t.TempDir(), store: testStore(t)}
	for _, user := range []string{"mistpyed@example.test", "mistyped@example.test"} {
		if err := a.SaveConfig(Config{User: user}); err != nil {
			t.Fatalf("%s: %v", user, err)
		}
	}
	if err := bindCacheAccount(a.dir, a.config()); err != nil {
		t.Fatal(err)
	}
	if err := a.store.setFolders([]Folder{{Name: "INBOX"}}); err != nil {
		t.Fatal(err)
	}
	a.store.db.Exec(`INSERT INTO label_state(label,uidvalidity,last_uid) VALUES('INBOX',1,1)`)
	if err := a.SaveConfig(Config{User: "other@example.test"}); err == nil {
		t.Error("switched accounts on a cache that had synced")
	}
}

func TestDialogStartsInARealFolder(t *testing.T) {
	a := &App{dir: t.TempDir(), cfg: Config{SaveDir: "Saved"}}
	if got := a.dialogDir(); got != "" {
		t.Errorf("missing folder: %q", got)
	}
	os.Mkdir(filepath.Join(a.dir, "Saved"), 0o755)
	if got := a.dialogDir(); got != filepath.Join(a.dir, "Saved") {
		t.Errorf("existing folder: %q", got)
	}
}

// TestImageCacheTotal: the running total notices when downloads pass the budget.
func TestImageCacheTotal(t *testing.T) {
	old := httpc
	t.Cleanup(func() { httpc = old })
	png := "\x89PNG\r\n\x1a\nfake"
	httpc = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: http.MaxBytesReader(nil, readCloser{strings.NewReader(png)}, 100), Request: r}, nil
	})}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "img"), 0o755)
	stale := filepath.Join(dir, "img", "stale")
	os.WriteFile(stale, nil, 0o644)
	os.Truncate(stale, imageCacheBudget-10)
	past := time.Now().Add(-time.Hour)
	os.Chtimes(stale, past, past)
	sweepImages(dir, imageTTL)
	for i := range 2 {
		if _, _, err := fetchImage(dir, fmt.Sprintf("https://x/%d.png", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("the cache grew past its budget")
	}
	if n := imageCacheSize[dir]; n > 100 {
		t.Errorf("total is %d after trimming", n)
	}
}

type readCloser struct{ *strings.Reader }

func (readCloser) Close() error { return nil }
