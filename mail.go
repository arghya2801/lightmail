package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	htmlcharset "golang.org/x/net/html/charset"
)

var clientOpts = &imapclient.Options{WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}}

func dial(c Config, opts *imapclient.Options) (*imapclient.Client, error) {
	if c.User == "" || c.Password == "" {
		return nil, errors.New("add your Gmail address and app password in Settings")
	}
	tc, err := tls.DialWithDialer(&net.Dialer{Timeout: 30 * time.Second}, "tcp", c.Host, &tls.Config{NextProtos: []string{"imap"}})
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", c.Host, err)
	}
	var conn net.Conn = tc
	if opts.UnilateralDataHandler == nil { // IDLE is silent on purpose
		conn = stallConn{tc}
	}
	cl := imapclient.New(conn, opts)
	// Google shows app passwords with spaces; IMAP wants them without.
	if err := cl.Login(c.User, strings.ReplaceAll(c.Password, " ", "")).Wait(); err != nil {
		cl.Close()
		return nil, fmt.Errorf("login failed (check the app password): %w", err)
	}
	return cl, nil
}

// stallConn gives up on a server that stops answering without closing the
// connection; imapclient alone would wait for it forever.
type stallConn struct{ net.Conn }

func (c stallConn) Write(b []byte) (int, error) {
	c.Conn.SetReadDeadline(time.Now().Add(stallTimeout))
	return c.Conn.Write(b)
}

func (c stallConn) SetReadDeadline(t time.Time) error {
	if t.IsZero() { // imapclient's "no limit", set after every response
		t = time.Now().Add(5 * stallTimeout)
	}
	return c.Conn.SetReadDeadline(t)
}

func (c stallConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		c.Conn.Close() // imapclient would set a new deadline and wait again
	}
	return n, err
}

var stallTimeout = time.Minute // var so tests can shrink it

// session is an IMAP connection that remembers which folder is selected.
type session struct {
	cl       *imapclient.Client
	sel      string
	validity uint32
}

func (s *session) open(box string) error {
	if s.sel == box {
		return nil
	}
	s.sel, s.validity = "", 0
	sel, err := s.cl.Select(box, nil).Wait()
	if err != nil {
		return fmt.Errorf("open folder %q: %w", box, err)
	}
	s.sel, s.validity = box, sel.UIDValidity
	return nil
}

var roles = map[imap.MailboxAttr]string{
	imap.MailboxAttrAll: "all", imap.MailboxAttrArchive: "archive", imap.MailboxAttrDrafts: "drafts",
	imap.MailboxAttrFlagged: "flagged", imap.MailboxAttrJunk: "junk", imap.MailboxAttrSent: "sent",
	imap.MailboxAttrTrash: "trash", imap.MailboxAttrImportant: "important",
}

// listFolders returns every selectable folder with its special-use role, which
// is how the app finds Trash or All Mail without hardcoding "[Gmail]/...".
func listFolders(cl *imapclient.Client) ([]Folder, error) {
	var opts *imap.ListOptions
	if caps := cl.Caps(); caps.Has(imap.CapListExtended) && caps.Has(imap.CapSpecialUse) {
		opts = &imap.ListOptions{ReturnSpecialUse: true}
	}
	list, err := cl.List("", "*", opts).Collect()
	if err != nil {
		return nil, err
	}
	out := []Folder{}
	for _, l := range list {
		if !slices.Contains(l.Attrs, imap.MailboxAttrNoSelect) && !slices.Contains(l.Attrs, imap.MailboxAttrNonExistent) {
			out = append(out, folderOf(l))
		}
	}
	slices.SortFunc(out, func(a, b Folder) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func folderOf(l *imap.ListData) Folder {
	f := Folder{Name: l.Mailbox}
	if strings.EqualFold(l.Mailbox, "INBOX") {
		f.Role = "inbox"
	}
	for _, a := range l.Attrs {
		if r, ok := roles[a]; ok {
			f.Role = r
		}
	}
	return f
}

// defaultSynced says whether a folder is ticked before the user picks: All Mail
// and Important only repeat messages that live in other folders.
func defaultSynced(f Folder) bool { return f.Role != "all" && f.Role != "important" }

var batch = 500 // var so tests can shrink it

// syncLabel brings one folder up to date: headers of new messages, then
// reconcile. Bodies are not fetched here. Commits every `batch` messages so
// memory stays flat and an interrupted sync resumes.
func (s *Store) syncLabel(ss *session, label string, progress func(int), redial ...func() (*imapclient.Client, error)) error {
	ss.sel, ss.validity = "", 0
	var opts *imap.SelectOptions
	if ss.cl.Caps().Has(imap.CapCondStore) {
		opts = &imap.SelectOptions{CondStore: true}
	}
	sel, err := ss.cl.Select(label, opts).Wait()
	if opts != nil && rejectedIMAP(err) {
		opts = nil
		sel, err = ss.cl.Select(label, nil).Wait()
	}
	if err != nil {
		return fmt.Errorf("open folder %q: %w", label, err)
	}
	ss.sel, ss.validity = label, sel.UIDValidity
	validity, last, checkpoint, err := s.syncState(label)
	if err != nil {
		return err
	}
	reset := validity != sel.UIDValidity
	if reset {
		last, checkpoint = 0, 0
	}
	highest := sel.HighestModSeq
	if opts == nil {
		highest = 0
	}
	type hdr struct {
		m   *Msg
		uid uint32
	}
	var got []hdr
	// save writes the headers received so far in one short transaction, so the
	// cache is never locked while waiting on the network.
	save := func() error {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if reset {
			if _, err := tx.Exec(`DELETE FROM message_labels WHERE label=?`, label); err != nil {
				return err
			}
		}
		prepared := preparedTx{tx, map[string]*sql.Stmt{}}
		for _, h := range got {
			if err := insertHeader(prepared, h.m, label, h.uid); err != nil {
				return err
			}
		}
		if err := setLabelState(tx, label, sel.UIDValidity, last); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		reset = false
		got = got[:0]
		return nil
	}
	n := 0
	if sel.NumMessages > 0 && (sel.UIDNext == 0 || uint32(sel.UIDNext) > last+1) {
		// Listed first, so each saved batch can move last forward: a server may
		// answer one big fetch in any order.
		var uids []imap.UID
		if next := uint32(sel.UIDNext); next != 0 && next-last-1 <= uint32(batch) {
			for uid := last + 1; uid < next; uid++ { // few enough to ask for without listing
				uids = append(uids, imap.UID(uid))
			}
		} else {
			d, err := ss.cl.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{{{Start: imap.UID(last + 1), Stop: 0}}}}, nil).Wait()
			if err != nil {
				return err
			}
			uids = slices.DeleteFunc(d.AllUIDs(), func(uid imap.UID) bool { return uint32(uid) <= last }) // "n:*" always returns the newest message
			slices.Sort(uids)
		}
		for chunk := range slices.Chunk(uids, batch) {
			cmd := ss.cl.Fetch(imap.UIDSetNum(chunk...), &imap.FetchOptions{
				UID: true, Flags: true, Envelope: true, RFC822Size: true, InternalDate: true,
			})
			for fm := cmd.Next(); fm != nil; fm = cmd.Next() {
				buf, err := fm.Collect()
				if err != nil {
					cmd.Close()
					return err
				}
				if buf.Envelope != nil && uint32(buf.UID) > last {
					got = append(got, hdr{envMsg(buf), uint32(buf.UID)})
					n++
				}
			}
			if err := cmd.Close(); err != nil {
				return err
			}
			last = uint32(chunk[len(chunk)-1])
			if err := save(); err != nil {
				return err
			}
			progress(n)
		}
	}
	if reset {
		if err := save(); err != nil {
			return err
		}
	}
	// Fetch attachment metadata separately so malformed structures cannot discard headers.
	rows, err := s.db.Query(`SELECT l.uid, m.to_addrs<>'' AND m.to_recipients IN ('[]','null') AND m.cc_recipients IN ('[]','null') FROM message_labels l JOIN messages m ON m.id=l.message_id WHERE l.label=? AND m.has_attachment=-1`, label)
	if err != nil {
		return err
	}
	var missing []imap.UID
	backfill := make(map[imap.UID]bool)
	for rows.Next() {
		var uid imap.UID
		var recipients bool
		if err := rows.Scan(&uid, &recipients); err != nil {
			rows.Close()
			return err
		}
		missing = append(missing, uid)
		if recipients {
			backfill[uid] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var fetchMetadata func([]imap.UID) error
	fetchMetadata = func(uids []imap.UID) error {
		withEnvelope := slices.ContainsFunc(uids, func(uid imap.UID) bool { return backfill[uid] })
		cmd := ss.cl.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
			UID: true, Envelope: withEnvelope, BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		})
		type metadata struct {
			at     bool
			to, cc string
		}
		items := make(map[imap.UID]metadata, len(uids))
		for fm := cmd.Next(); fm != nil; fm = cmd.Next() {
			buf, err := fm.Collect()
			if err != nil {
				cmd.Close()
				return err
			}
			if buf.BodyStructure != nil {
				m := metadata{at: structureHasAttachment(buf.BodyStructure)}
				if backfill[buf.UID] && buf.Envelope != nil {
					recipients := envMsg(buf)
					to, _ := json.Marshal(recipients.ToAddrs)
					cc, _ := json.Marshal(recipients.CcAddrs)
					m.to, m.cc = string(to), string(cc)
				}
				items[buf.UID] = m
			}
		}
		err := cmd.Close()
		if err == nil {
			tx, err := s.db.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			for uid, m := range items {
				if _, err := tx.Exec(`UPDATE messages SET has_attachment=?1,
					to_recipients=coalesce(nullif(?5,''),to_recipients),cc_recipients=coalesce(nullif(?6,''),cc_recipients)
					WHERE has_attachment=-1 AND id IN
					(SELECT l.message_id FROM message_labels l JOIN label_state st ON st.label=l.label
					WHERE l.label=?2 AND l.uid=?3 AND st.uidvalidity=?4)`, m.at, label, uid, sel.UIDValidity, m.to, m.cc); err != nil {
					return err
				}
			}
			return tx.Commit()
		}
		if len(redial) == 0 || !strings.Contains(err.Error(), "in body-") {
			return err
		}
		ss.cl.Close()
		cl, err := redial[0]()
		if err != nil {
			return err
		}
		ss.cl, ss.sel, ss.validity = cl, "", 0
		if err := openUIDs(ss, label, sel.UIDValidity); err != nil {
			return err
		}
		if len(uids) == 1 {
			if err := s.fetchBodies(ss, label, uids); err != nil {
				return err
			}
			_, err := s.db.Exec(`UPDATE messages SET has_attachment=-2
				WHERE has_attachment=-1 AND id IN
				(SELECT l.message_id FROM message_labels l JOIN label_state st ON st.label=l.label
				JOIN bodies b ON b.id=l.message_id WHERE l.label=?1 AND l.uid=?2 AND st.uidvalidity=?3)`,
				label, uids[0], sel.UIDValidity)
			return err
		}
		mid := len(uids) / 2
		if err := fetchMetadata(uids[:mid]); err != nil {
			return err
		}
		return fetchMetadata(uids[mid:])
	}
	for start := 0; start < len(missing); start += batch {
		if err := fetchMetadata(missing[start:min(start+batch, len(missing))]); err != nil {
			return err
		}
	}
	if highest != 0 && !ss.cl.Caps().Has(imap.CapCondStore) {
		highest = 0
	}
	if n == 0 && checkpoint != 0 && highest == checkpoint {
		var local uint32
		if err := s.db.QueryRow(`SELECT count(*) FROM message_labels WHERE label=?`, label).Scan(&local); err != nil {
			return err
		}
		if local == sel.NumMessages { // no flag changed, nothing came or went
			return nil
		}
	}
	return s.reconcile(ss.cl, label, sel.UIDValidity, checkpoint, highest)
}

func structureHasAttachment(structure imap.BodyStructure) bool {
	var found bool
	structure.Walk(func(_ []int, part imap.BodyStructure) bool {
		if found {
			return false
		}
		if p, ok := part.(*imap.BodyStructureSinglePart); ok {
			if p.ID != "" && strings.HasPrefix(p.MediaType(), "image/") {
				return true
			}
			d := p.Disposition()
			found = (d != nil && strings.EqualFold(d.Value, "attachment")) || p.Filename() != "" || !strings.HasPrefix(p.MediaType(), "text/")
		}
		return !found
	})
	return found
}

func envMsg(buf *imapclient.FetchMessageBuffer) *Msg {
	e := buf.Envelope
	m := &Msg{Subject: e.Subject, MessageID: e.MessageID, Size: buf.RFC822Size,
		Read: slices.Contains(buf.Flags, imap.FlagSeen), Flagged: slices.Contains(buf.Flags, imap.FlagFlagged),
		attachmentUnknown: buf.BodyStructure == nil}
	if buf.BodyStructure != nil {
		m.HasAttachment = structureHasAttachment(buf.BodyStructure)
	}
	m.Date = e.Date.Unix()
	if e.Date.IsZero() {
		m.Date = buf.InternalDate.Unix()
	}
	if len(e.From) > 0 {
		m.FromName, m.FromAddr = e.From[0].Name, strings.ToLower(e.From[0].Addr())
	}
	if m.FromName == "" {
		m.FromName = m.FromAddr
	}
	var to []string
	for _, a := range append(slices.Clone(e.To), e.Cc...) {
		if a.Name != "" {
			to = append(to, a.Name)
		} else if a.Mailbox != "" {
			to = append(to, a.Addr())
		}
	}
	m.To = strings.Join(to, ", ")
	for _, a := range e.To {
		m.ToAddrs = append(m.ToAddrs, recipient(a.Name, a.Addr()))
	}
	for _, a := range e.Cc {
		m.CcAddrs = append(m.CcAddrs, recipient(a.Name, a.Addr()))
	}
	if m.MessageID == "" {
		m.MessageID = synthID(m)
	}
	if len(e.InReplyTo) > 0 {
		m.InReplyTo = e.InReplyTo[0]
	}
	return m
}

func recipient(name, address string) string {
	if name != "" {
		return name + " <" + address + ">"
	}
	return address
}

// synthID stands in for a missing Message-ID, stable across folders.
func synthID(m *Msg) string {
	sum := sha256.Sum256([]byte(m.FromAddr + m.Subject + fmt.Sprint(m.Date)))
	return "nomsgid-" + hex.EncodeToString(sum[:8])
}

// reconcile makes the folder's local rows match the server: rows whose UID
// is gone (archived, deleted, moved elsewhere) are dropped, and read/starred
// follow the server unless a local change is still waiting to be pushed.
func (s *Store) reconcile(cl *imapclient.Client, label string, validity uint32, checkpoint, highest uint64) error {
	since := s.mark() // before asking, so anything done here meanwhile is newer than the answer
	search := func(c *imap.SearchCriteria) (map[uint32]bool, error) {
		d, err := cl.UIDSearch(c, nil).Wait()
		if err != nil {
			return nil, err
		}
		set := map[uint32]bool{}
		for _, u := range d.AllUIDs() {
			set[uint32(u)] = true
		}
		return set, nil
	}
	all, err := search(&imap.SearchCriteria{})
	if err != nil {
		return err
	}
	if checkpoint != 0 && highest >= checkpoint {
		delta := map[uint32][]imap.Flag{}
		if highest > checkpoint {
			delta, err = changedFlags(cl, checkpoint)
		}
		if err == nil && delta != nil {
			return s.matchFlags(label, validity, all, func(uid uint32) (read, starred, known bool) {
				flags, known := delta[uid]
				return slices.Contains(flags, imap.FlagSeen), slices.Contains(flags, imap.FlagFlagged), known
			}, since, highest, false)
		}
		if err != nil && !rejectedIMAP(err) {
			return err
		}
		highest = 0
	}
	unseen, err := search(&imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}})
	if err != nil {
		return err
	}
	flagged, err := search(&imap.SearchCriteria{Flag: []imap.Flag{imap.FlagFlagged}})
	if err != nil {
		return err
	}
	return s.matchFlags(label, validity, all, fullFlags(unseen, flagged), since, highest, true)
}

func rejectedIMAP(err error) bool {
	var response *imap.Error
	return errors.As(err, &response) && (response.Type == imap.StatusResponseTypeBad || response.Type == imap.StatusResponseTypeNo)
}

func changedFlags(cl *imapclient.Client, checkpoint uint64) (map[uint32][]imap.Flag, error) {
	cmd := cl.Fetch(imap.UIDSet{{Start: 1, Stop: 0}}, &imap.FetchOptions{UID: true, Flags: true, ModSeq: true, ChangedSince: checkpoint})
	changed := make(map[uint32][]imap.Flag)
	valid := true
	for fm := cmd.Next(); fm != nil; fm = cmd.Next() {
		var uid uint32
		var modSeq uint64
		var flags []imap.Flag
		var hasFlags bool
		for item := fm.Next(); item != nil; item = fm.Next() {
			switch v := item.(type) {
			case imapclient.FetchItemDataUID:
				uid = uint32(v.UID)
			case imapclient.FetchItemDataModSeq:
				modSeq = v.ModSeq
			case imapclient.FetchItemDataFlags:
				flags, hasFlags = v.Flags, true
			}
		}
		if uid == 0 || modSeq <= checkpoint || !hasFlags {
			valid = false
			continue
		}
		changed[uid] = flags
	}
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	if !valid {
		return nil, nil
	}
	return changed, nil
}

func fullFlags(unseen, flagged map[uint32]bool) func(uint32) (bool, bool, bool) {
	return func(uid uint32) (read, starred, known bool) {
		return !unseen[uid], flagged[uid], true
	}
}

// match applies what the server said about label's UIDs to the cache. A
// message changed here after since (moved, undone, read, starred, pushed) is
// left alone: the server answered before that change, and the next sync sees it.
func (s *Store) match(label string, all, unseen, flagged map[uint32]bool, since uint64) error {
	return s.matchFlags(label, 0, all, fullFlags(unseen, flagged), since, 0, true)
}

func (s *Store) matchFlags(label string, validity uint32, all map[uint32]bool, flags func(uint32) (bool, bool, bool), since, highest uint64, full bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if validity != 0 {
		var current uint32
		err := tx.QueryRow(`SELECT uidvalidity FROM label_state WHERE label=?`, label).Scan(&current)
		if err != nil {
			return err
		}
		if validity != current {
			return fmt.Errorf("UID validity changed for %q during sync", label)
		}
	}
	type row struct {
		uid                    uint32
		id                     int64
		read, flagged, pending bool
	}
	rows, err := tx.Query(`SELECT l.uid, m.id, m.read, m.flagged, EXISTS(SELECT 1 FROM pending_flags p WHERE p.message_id=m.id)
		FROM message_labels l JOIN messages m ON m.id=l.message_id WHERE l.label=?`, label)
	if err != nil {
		return err
	}
	var local []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.uid, &r.id, &r.read, &r.flagged, &r.pending); err != nil {
			rows.Close()
			return err
		}
		local = append(local, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}

	// Checked inside the transaction: a change touches before it writes, and
	// can't write until this commits, so none slips between check and update.
	advance := true
	for _, r := range local {
		read, starred, known := flags(r.uid)
		different := known && (r.read != read || r.flagged != starred)
		if s.changedSince(r.id, since) {
			if all[r.uid] && known {
				advance = false
			}
			continue
		}
		switch {
		case !all[r.uid]:
			_, err = tx.Exec(`DELETE FROM message_labels WHERE label=? AND uid=?`, label, r.uid)
		case different && r.pending:
			advance = false
		case different:
			_, err = tx.Exec(`UPDATE messages SET read=?, flagged=? WHERE id=?`, read, starred, r.id)
		}
		if err != nil {
			return err
		}
	}
	if validity != 0 && (advance || full) {
		if !advance {
			highest = 0
		}
		if _, err := tx.Exec(`UPDATE label_state SET modseq=? WHERE label=?`, fmt.Sprint(highest), label); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// fetchBodies downloads whole messages by UID in label and caches them.
func (s *Store) fetchBodies(ss *session, label string, uids []imap.UID) error {
	if len(uids) == 0 {
		return nil
	}
	if err := s.openCached(ss, label); err != nil {
		return err
	}
	_, _, err := s.readBodies(ss, label, uids)
	return err
}

func (s *Store) fetchBody(ss *session, label string, uid, validity uint32) ([]byte, *Msg, error) {
	if err := openUIDs(ss, label, validity); err != nil {
		return nil, nil, err
	}
	raw, parsed, err := s.readBodies(ss, label, []imap.UID{imap.UID(uid)})
	if err == nil && raw == nil {
		err = errors.New("message is no longer on the server")
	}
	return raw, parsed, err
}

func (s *Store) readBodies(ss *session, label string, uids []imap.UID) ([]byte, *Msg, error) {
	sec := &imap.FetchItemBodySection{Peek: true}
	uidSet := imap.UIDSetNum(uids...)
	cmd := ss.cl.Fetch(uidSet, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{sec}})
	defer cmd.Close()
	var raw []byte
	var parsed *Msg
	for fm := cmd.Next(); fm != nil; fm = cmd.Next() {
		buf, err := fm.Collect()
		if err != nil {
			return nil, nil, err
		}
		if body := buf.FindBodySection(sec); body != nil && uidSet.Contains(buf.UID) {
			_, m, err := s.setBodyParsed(label, uint32(buf.UID), ss.validity, body)
			if err != nil {
				return nil, nil, err
			}
			if len(uids) == 1 {
				raw, parsed = body, m
			}
		}
	}
	return raw, parsed, cmd.Close()
}

// prefetchInbox is how many of the Inbox's newest messages get their bodies
// downloaded after a sync, so the common case opens without a round trip.
// prefetchShown and prefetchChunk limit one message and one request of
// Prefetch, which a click may wait for.
const prefetchInbox, prefetchMax, prefetchBudget, prefetchShown, prefetchChunk = 200, 2 << 20, 32 << 20, 512 << 10, 256 << 10

type bodyRef struct {
	label         string
	uid, validity uint32
	size          int
}

// missingShown says where to download the ids, in order, whose bodies aren't
// cached and are under prefetchShown, from label where it holds them.
func (s *Store) missingShown(ids []int64, label string) ([]bodyRef, error) {
	j, _ := json.Marshal(ids)
	rows, err := s.db.Query(`SELECT l.label, l.uid, coalesce(st.uidvalidity,0), m.size FROM json_each(?1) i JOIN messages m ON m.id=i.value
		JOIN message_labels l ON l.message_id=m.id AND l.label=(SELECT label FROM message_labels WHERE message_id=m.id ORDER BY label<>?2, label LIMIT 1)
		LEFT JOIN label_state st ON st.label=l.label
		WHERE m.size<?3 AND NOT EXISTS(SELECT 1 FROM bodies b WHERE b.id=m.id) ORDER BY i.key`, string(j), label, prefetchShown)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []bodyRef
	for rows.Next() {
		var r bodyRef
		if err := rows.Scan(&r.label, &r.uid, &r.validity, &r.size); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) missingBodies(label string, newest int) ([]imap.UID, error) {
	rows, err := s.db.Query(`SELECT uid, size FROM (SELECT l.uid, m.id, m.size, m.date FROM message_labels l JOIN messages m ON m.id=l.message_id
		WHERE l.label=? ORDER BY m.date DESC, l.uid DESC LIMIT ?) n
		WHERE size>0 AND size<? AND NOT EXISTS(SELECT 1 FROM bodies b WHERE b.id=n.id)
		ORDER BY date DESC, uid DESC`, label, newest, prefetchMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []imap.UID
	var total int64
	for rows.Next() {
		var u uint32
		var size int64
		if err := rows.Scan(&u, &size); err != nil {
			return nil, err
		}
		total += size
		if total > prefetchBudget {
			break
		}
		out = append(out, imap.UID(u))
	}
	return out, rows.Err()
}

func (s *Store) prefetchBodies(ss *session, label string, newest int) error {
	uids, err := s.missingBodies(label, newest)
	if err != nil {
		return err
	}
	return s.fetchBodies(ss, label, uids)
}

// pushFlags sends queued read/starred changes to the server, one command per
// folder and change. Gmail keeps flags per message, not per label, so storing
// them in any one folder is enough. Rows stay queued on error, so the next
// call retries them.
func (s *Store) pushFlags(ss *session) error {
	type item struct {
		id          int64
		flag, label string
		value       bool
		uid         uint32
		validity    uint32
	}
	rows, err := s.db.Query(`SELECT p.message_id, p.flag, p.value, l.label, l.uid, COALESCE(st.uidvalidity, 0) FROM pending_flags p
		JOIN message_labels l ON l.message_id=p.message_id LEFT JOIN label_state st ON st.label=l.label
		WHERE l.label=(SELECT min(label) FROM message_labels WHERE message_id=p.message_id)
		ORDER BY l.label, st.uidvalidity, p.flag, p.value, l.uid`)
	if err != nil {
		return err
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.flag, &it.value, &it.label, &it.uid, &it.validity); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var failed error
	for len(items) > 0 {
		it := items[0]
		n := slices.IndexFunc(items, func(o item) bool {
			return o.label != it.label || o.validity != it.validity || o.flag != it.flag || o.value != it.value
		})
		if n < 0 {
			n = len(items)
		}
		n = min(n, batch)
		uids, ids := make([]imap.UID, n), make([]int64, n)
		for i, o := range items[:n] {
			uids[i], ids[i] = imap.UID(o.uid), o.id
		}
		items = items[n:]
		if err := openUIDs(ss, it.label, it.validity); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		op := imap.StoreFlagsDel
		if it.value {
			op = imap.StoreFlagsAdd
		}
		store := &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{imap.Flag(it.flag)}}
		if err := ss.cl.Store(imap.UIDSetNum(uids...), store, nil).Close(); err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		s.touch(ids...) // the server changed after any reconcile already asking it
		// Only if unchanged: a toggle made during the push stays queued.
		j, _ := json.Marshal(ids)
		if _, err := s.db.Exec(`DELETE FROM pending_flags WHERE message_id IN (SELECT value FROM json_each(?)) AND flag=? AND value=?`, string(j), it.flag, it.value); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

type Attachment struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Size int    `json:"size"`
	Open bool   `json:"open"` // safe to hand to its default app; see canOpen
}

var cidRef = regexp.MustCompile(`(?i)cid:[^\s"'<>(),]+`)

// parseMsg reads a raw message: headers, the HTML to show (plain text wrapped
// in <pre> if there is no HTML part, cid: images inlined as data URIs), its
// visible text for search, and its attachments, in a stable order.
func parseMsg(raw []byte) (*Msg, error) { return parseReader(bytes.NewReader(raw)) }

func parseReader(raw io.Reader) (*Msg, error) {
	entity, err := message.Read(raw)
	if err != nil && !readable(err) {
		return nil, err
	}
	h := mail.Header{Header: entity.Header}
	m := &Msg{}
	m.Subject, _ = h.Subject()
	if d, err := h.Date(); err == nil {
		m.Date = d.Unix()
	}
	if from, err := h.AddressList("From"); err == nil && len(from) > 0 {
		m.FromName, m.FromAddr = from[0].Name, strings.ToLower(from[0].Address)
	}
	if m.FromName == "" {
		m.FromName = m.FromAddr
	}
	m.MessageID, _ = h.MessageID()
	for _, field := range []struct {
		name      string
		addresses *[]string
	}{{"To", &m.ToAddrs}, {"Cc", &m.CcAddrs}} {
		if addresses, err := h.AddressList(field.name); err == nil {
			for _, a := range addresses {
				*field.addresses = append(*field.addresses, recipient(a.Name, a.Address))
			}
		}
	}
	if m.MessageID == "" {
		m.MessageID = synthID(m)
	}
	m.Unsubscribe, m.OneClick = unsubscribeLink(h.Get("List-Unsubscribe"), h.Get("List-Unsubscribe-Post"))

	cids := map[string]string{}
	var inline []string // cids in message order
	htmlBody, err := readMIMEParts(entity, func(part *message.Entity) (string, error) {
		at, cid := mimeAttachment(part)
		if at.Name != "" {
			size, _ := io.Copy(io.Discard, part.Body) // a damaged file fails when saved; the text is still readable
			at.Size = int(size)
			m.Attachments = append(m.Attachments, at)
			return "", nil
		}
		if at.Type == "text/x-amp-html" {
			return "", nil
		}
		b, err := io.ReadAll(part.Body)
		if err != nil && !(errors.Is(err, io.ErrUnexpectedEOF) && len(b) > 0) { // cut short: show what arrived
			return "", err
		}
		if cid != "" {
			if cids[cid] == "" {
				inline = append(inline, cid)
			}
			cids[cid] = "data:" + at.Type + ";base64," + base64.StdEncoding.EncodeToString(b)
			return "", nil
		}
		if !utf8.Valid(b) { // no charset, or a wrong one
			if enc, _, _ := htmlcharset.DetermineEncoding(b, ""); enc != nil {
				if decoded, err := enc.NewDecoder().Bytes(b); err == nil {
					b = decoded
				}
			}
		}
		if at.Type == "text/plain" {
			return `<pre style="white-space:pre-wrap;font:inherit">` + html.EscapeString(string(b)) + `</pre>`, nil
		}
		return string(b), nil
	})
	if err != nil {
		return nil, fmt.Errorf("read MIME body: %w", err)
	}
	m.Text = htmlText(htmlBody)
	// A small message can repeat one big image thousands of times.
	room := 64 << 20
	used := map[string]bool{}
	m.HTML = cidRef.ReplaceAllStringFunc(htmlBody, func(ref string) string {
		id, err := url.PathUnescape(ref[4:])
		if err != nil || cids[id] == "" || len(cids[id]) > room {
			return ref
		}
		room -= len(cids[id])
		used[id] = true
		return cids[id]
	})
	for _, cid := range inline { // nothing in the text shows these, so they'd be lost
		if !used[cid] && len(cids[cid]) <= room {
			room -= len(cids[cid])
			m.HTML += `<p><img src="` + html.EscapeString(cids[cid]) + `"></p>`
		}
	}
	return m, nil
}

// readable errors leave the part usable, just not decoded.
func readable(err error) bool {
	return message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)
}

func readMIMEParts(part *message.Entity, visit func(*message.Entity) (string, error)) (string, error) {
	mr := part.MultipartReader()
	if mr == nil {
		return visit(part)
	}
	var sections []string
	for n := 0; ; n++ {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil && !readable(err) {
			if n > 0 { // cut short: keep the parts that arrived
				break
			}
			return "", err
		}
		section, err := readMIMEParts(p, visit)
		if err != nil {
			return "", err
		}
		if section != "" {
			sections = append(sections, section)
		}
	}
	ct, _, _ := part.Header.ContentType()
	if ct == "multipart/alternative" && len(sections) > 0 {
		return sections[len(sections)-1], nil
	}
	return strings.Join(sections, "\n"), nil
}

func mimeAttachment(part *message.Entity) (Attachment, string) {
	ct, params, _ := part.Header.ContentType()
	disp, disposition, _ := part.Header.ContentDisposition()
	name := cmp.Or(disposition["filename"], params["name"])
	at := Attachment{Type: ct}
	if disp != "attachment" {
		if name == "" && (ct == "text/html" || ct == "text/plain" || ct == "text/x-amp-html") {
			return at, ""
		}
		if cid := strings.Trim(part.Header.Get("Content-Id"), "<> "); cid != "" && strings.HasPrefix(ct, "image/") {
			return at, cid
		}
	}
	at.Name = cmp.Or(name, "attachment")
	at.Open = canOpen(at.Name)
	return at, ""
}

func selectAttachment(raw io.Reader, index int) (Attachment, io.Reader, error) {
	missing := errors.New("no such attachment")
	if index < 0 {
		return Attachment{}, nil, missing
	}
	entity, err := message.Read(raw)
	if err != nil && !readable(err) {
		return Attachment{}, nil, err
	}
	var selected Attachment
	var body io.Reader
	found := errors.New("attachment selected")
	_, err = readMIMEParts(entity, func(part *message.Entity) (string, error) {
		at, _ := mimeAttachment(part)
		if at.Name != "" {
			if index == 0 {
				selected, body = at, part.Body
				return "", found
			}
			index--
		}
		return "", nil
	})
	if err == found {
		return selected, body, nil
	}
	if err == nil {
		err = missing
	}
	return Attachment{}, nil, err
}

// unsubscribeLink picks the first web link, falling back to a mail link.
func unsubscribeLink(list, post string) (link string, oneClick bool) {
	for rest := list; ; {
		_, after, ok := strings.Cut(rest, "<")
		if !ok {
			break
		}
		u, next, ok := strings.Cut(after, ">")
		if !ok {
			break
		}
		rest = next
		u = strings.Join(strings.Fields(u), "") // folded headers can split a long URL
		lower := strings.ToLower(u)
		if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
			return u, strings.HasPrefix(lower, "https://") && strings.EqualFold(strings.TrimSpace(post), "List-Unsubscribe=One-Click")
		}
		if strings.HasPrefix(lower, "mailto:") && link == "" {
			link = u
		}
	}
	return link, false
}

// oneClickUnsubscribe sends the RFC 8058 POST. It goes through httpc, so like
// images it can't reach local or private addresses.
func oneClickUnsubscribe(u string) error {
	req, err := http.NewRequest("POST", u, strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := *httpc
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("the sender's server answered %d", resp.StatusCode)
	}
	return nil
}

// htmlText extracts visible text, used for search.
func htmlText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	skip := 0
	for {
		switch z.Next() {
		case html.ErrorToken:
			return strings.Join(strings.Fields(b.String()), " ")
		case html.StartTagToken:
			if n, _ := z.TagName(); string(n) == "style" || string(n) == "script" || string(n) == "title" {
				skip++
			}
		case html.EndTagToken:
			if n, _ := z.TagName(); string(n) == "style" || string(n) == "script" || string(n) == "title" {
				skip--
			}
		case html.TextToken:
			if skip <= 0 {
				b.Write(z.Text())
				b.WriteByte(' ')
			}
		}
	}
}

const csp = `default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; font-src data:`

// rewrite makes newsletter HTML safe to show: tracking pixels dropped, every
// remote image routed through imgSrc, refresh/redirect meta and tags that can
// reach the network another way removed, CSP added.
// Scripts are blocked by the iframe sandbox, not here.
func rewrite(src string, imgSrc func(u string) string, images bool) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return ""
	}
	// Responsive mail hides its mobile images and shows them from a media query.
	unhidable := strings.Contains(src, "@media")
	var head *html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; {
			next := c.NextSibling
			if c.Type == html.ElementNode {
				if st := attr(c, "style"); st != "" {
					setAttr(c, "style", rewriteCSS(st, imgSrc))
				}
				if u := cleanURL(attr(c, "background")); u != "" { // old-style table backgrounds
					if remote(u) {
						u = imgSrc(u)
					} else if !strings.HasPrefix(u, "data:image/") {
						u = ""
					}
					setAttr(c, "background", u)
				}
				switch c.DataAtom {
				case atom.Head:
					head = c
				case atom.Style:
					if t := c.FirstChild; t != nil && t.Type == html.TextNode {
						t.Data = rewriteCSS(t.Data, imgSrc)
					}
				case atom.Script, atom.Iframe, atom.Object, atom.Embed, atom.Base, atom.Link, atom.Source, atom.Meta:
					if c.DataAtom != atom.Meta || attr(c, "http-equiv") != "" {
						n.RemoveChild(c)
						c = next
						continue
					}
				case atom.Img:
					if isPixel(c, unhidable) {
						n.RemoveChild(c)
						c = next
						continue
					}
					setAttr(c, "srcset", "")
					if u := cleanURL(attr(c, "src")); remote(u) {
						setAttr(c, "src", imgSrc(u))
					} else if !strings.HasPrefix(u, "data:image/") {
						setAttr(c, "src", "")
					}
				}
				walk(c)
			}
			c = next
		}
	}
	walk(doc)
	if head != nil {
		policy := csp
		if !images {
			policy = strings.Replace(policy, "img-src 'self' data:", "img-src data:", 1)
		}
		meta := &html.Node{Type: html.ElementNode, Data: "meta", DataAtom: atom.Meta, Attr: []html.Attribute{
			{Key: "http-equiv", Val: "Content-Security-Policy"}, {Key: "content", Val: policy}}}
		head.InsertBefore(meta, head.FirstChild)
	}
	var b strings.Builder
	b.Grow(len(src) + len(src)/8)
	if err := html.Render(&b, doc); err != nil {
		return ""
	}
	return b.String()
}

// cleanURL drops the tabs and line breaks browsers ignore inside URLs, which
// mail wraps long tracking links with.
func cleanURL(u string) string {
	u = strings.TrimSpace(urlBreaks.Replace(u))
	if strings.HasPrefix(u, "//") {
		u = "https:" + u
	}
	return u
}

var urlBreaks = strings.NewReplacer("\t", "", "\n", "", "\r", "")

func remote(u string) bool {
	u = strings.ToLower(u)
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

// cssImage finds background images in CSS. Fonts and @import are left alone:
// the CSP blocks them, and the image proxy would refuse them anyway.
var cssImage = regexp.MustCompile(`(?i)(background(?:-image)?\s*:[^;{}]*?url\(\s*)(['"]?)([^'")]*)['"]?(\s*\))`)

// rewriteCSS routes remote background images through imgSrc, as rewrite does for <img>.
func rewriteCSS(css string, imgSrc func(string) string) string {
	if !strings.Contains(css, "(") {
		return css
	}
	return cssImage.ReplaceAllStringFunc(css, func(s string) string {
		p := cssImage.FindStringSubmatch(s)
		if u := cleanURL(p[3]); remote(u) {
			return p[1] + `"` + imgSrc(u) + `"` + p[4]
		}
		return s
	})
}

// isPixel spots tracking images: 0 or 1 pixel wide or high, by attribute or CSS,
// and hidden ones, unless a media query in the mail could show them.
func isPixel(n *html.Node, unhidable bool) bool {
	css := map[string]string{}
	for _, d := range strings.Split(strings.ToLower(attr(n, "style")), ";") {
		if k, v, ok := strings.Cut(d, ":"); ok {
			css[strings.TrimSpace(k)] = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "!important"))
		}
	}
	w, h := cmp.Or(css["width"], attr(n, "width")), cmp.Or(css["height"], attr(n, "height")) // CSS wins, as when rendered
	tiny := func(v string) bool { v = strings.TrimSpace(strings.TrimSuffix(v, "px")); return v == "0" || v == "1" }
	return (tiny(w) && tiny(h)) || (tiny(w) && h == "") || (tiny(h) && w == "") ||
		strings.TrimSuffix(css["width"], "px") == "0" || (css["display"] == "none" && !unhidable)
}

func attr(n *html.Node, k string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, k) {
			return a.Val
		}
	}
	return ""
}

// setAttr sets (or with "" removes) attribute k.
func setAttr(n *html.Node, k, v string) {
	for i, a := range n.Attr {
		if strings.EqualFold(a.Key, k) {
			if v == "" {
				n.Attr = slices.Delete(n.Attr, i, i+1)
			} else {
				n.Attr[i].Val = v
			}
			return
		}
	}
	if v != "" {
		n.Attr = append(n.Attr, html.Attribute{Key: k, Val: v})
	}
}

// Bypass browser responses cached before image validation was added.
func proxied(u string) string { return "/img?u=" + url.QueryEscape(u) + "&v=2" }

var httpc = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
	// Direct connections let Control validate the actual destination, including redirects.
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, Control: imageAddress}).DialContext,
	TLSHandshakeTimeout: 10 * time.Second,
	// A newsletter's images mostly come from one server.
	ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second,
}}

func imageAddress(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || netip.MustParsePrefix("240.0.0.0/4").Contains(ip) {
		return errors.New("remote images cannot access local or private network addresses")
	}
	return nil
}

func imageType(body []byte) (string, error) {
	ct := http.DetectContentType(body)
	if !strings.HasPrefix(ct, "image/") {
		return "", errors.New("remote response is not an image")
	}
	return ct, nil
}

// imageTTL is how long a cached image survives without being shown.
const imageTTL = 30 * 24 * time.Hour

const maxImageSize = 10 << 20
const imageCacheBudget = 256 << 20

type imageDownload struct {
	done  chan struct{}
	body  []byte
	ctype string
	err   error
}

var imageDownloads = struct {
	sync.Mutex
	active map[string]*imageDownload
}{active: map[string]*imageDownload{}}

var imageCacheMu sync.Mutex // guards the img folders and imageCacheSize

// imageCacheSize is each cache's size on disk, so a download needn't list them all.
var imageCacheSize = map[string]int64{}

// fetchImage returns an image from the disk cache, downloading it once. A hit
// renews the file's time, which is what sweepImages goes by.
func fetchImage(dir, u string) ([]byte, string, error) {
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return nil, "", errors.New("bad image url")
	}
	sum := sha256.Sum256([]byte(u))
	path := filepath.Join(dir, "img", hex.EncodeToString(sum[:]))
	imageDownloads.Lock()
	if active := imageDownloads.active[path]; active != nil {
		imageDownloads.Unlock()
		<-active.done
		return active.body, active.ctype, active.err
	}
	download := &imageDownload{done: make(chan struct{})}
	imageDownloads.active[path] = download
	imageDownloads.Unlock()
	download.body, download.ctype, download.err = readImage(dir, path, u)
	imageDownloads.Lock()
	delete(imageDownloads.active, path)
	close(download.done)
	imageDownloads.Unlock()
	return download.body, download.ctype, download.err
}

func readImage(dir, path, u string) (body []byte, ctype string, err error) {
	if f, err := os.Open(path); err == nil {
		b, readErr := io.ReadAll(io.LimitReader(f, maxImageSize+513))
		f.Close()
		if header, cached, ok := bytes.Cut(b, []byte{'\n'}); readErr == nil && ok && len(header) <= 512 && len(cached) <= maxImageSize {
			if ctype, err := imageType(cached); err == nil {
				now := time.Now()
				os.Chtimes(path, now, now)
				return cached, ctype, nil
			}
		}
		os.Remove(path)
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil { // mail is full of malformed URLs
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", fmt.Errorf("image %s: %s", u, resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxImageSize+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxImageSize {
		return nil, "", errors.New("image exceeds 10 MB")
	}
	ctype, err = imageType(body)
	if err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".download-*")
	if err == nil {
		defer os.Remove(f.Name())
		_, writeErr := f.Write(append([]byte(ctype+"\n"), body...))
		closeErr := f.Close()
		if writeErr == nil && closeErr == nil {
			imageCacheMu.Lock()
			if os.Rename(f.Name(), path) == nil {
				size, known := imageCacheSize[dir]
				imageCacheSize[dir] = size + int64(len(body))
				if !known || imageCacheSize[dir] > imageCacheBudget {
					trimImages(dir, imageTTL)
				}
			}
			imageCacheMu.Unlock()
		}
	}
	return body, ctype, nil
}

// sweepImages deletes cached images not shown for longer than ttl. One the
// WebView still holds is simply downloaded again if it's ever asked for.
func sweepImages(dir string, ttl time.Duration) {
	imageCacheMu.Lock()
	defer imageCacheMu.Unlock()
	trimImages(dir, ttl)
}

func trimImages(dir string, ttl time.Duration) {
	imgDir := filepath.Join(dir, "img")
	ents, _ := os.ReadDir(imgDir)
	var cached []os.FileInfo
	var total int64
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if time.Since(info.ModTime()) > ttl {
			if os.Remove(filepath.Join(imgDir, e.Name())) == nil {
				continue
			}
		}
		if !strings.HasPrefix(e.Name(), ".download-") {
			cached = append(cached, info)
			total += info.Size()
		}
	}
	defer func() { imageCacheSize[dir] = total }()
	if total <= imageCacheBudget {
		return
	}
	slices.SortFunc(cached, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, info := range cached {
		if os.Remove(filepath.Join(imgDir, info.Name())) == nil {
			total -= info.Size()
		}
		if total <= imageCacheBudget/10*9 { // room for the next downloads
			break
		}
	}
}
