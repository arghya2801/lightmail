package main

import (
	"bytes"
	"cmp"
	"compress/flate"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

type Config struct {
	Host           string `json:"host"`
	User           string `json:"user"`
	Password       string `json:"password,omitempty"`
	PasswordError  string `json:"passwordError,omitempty"`
	passwordCipher string
	cipherPassword string
	Labels         []string `json:"labels"` // folders to sync
	SaveDir        string   `json:"saveDir"`
	SyncMinutes    int      `json:"syncMinutes"`
	Density        string   `json:"density"`    // "comfortable" or "compact"
	Layout         string   `json:"layout"`     // "cards" (list beside the message) or "table" (columns above it)
	Scale          int      `json:"scale"`      // interface size in percent
	ReaderZoom     int      `json:"readerZoom"` // message body zoom in percent
	// Remote images are tracking beacons as often as pictures. With BlockImages
	// set they load only for senders on this list, or when asked.
	BlockImages  bool     `json:"blockImages"`
	ImageSenders []string `json:"imageSenders"`
	// Snoozed maps a Message-ID to when it returns to the Inbox (Unix seconds).
	// It lives here rather than in the cache, so deleting cache.db can't strand mail in All Mail.
	Snoozed map[string]int64 `json:"snoozed,omitempty"`
}

// dataDir picks where settings and the cache live: $LIGHTMAIL_DATA if set; a "data"
// folder beside the exe when a file named "portable" sits next to it; else %APPDATA%.
func dataDir() (dir string, portable bool) {
	if exe, err := os.Executable(); err == nil {
		if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "portable")); err == nil {
			dir, portable = filepath.Join(filepath.Dir(exe), "data"), true
		}
	}
	if !portable {
		d, err := os.UserConfigDir()
		if err != nil {
			d = "."
		}
		dir = filepath.Join(d, "lightmail")
	}
	if env := os.Getenv("LIGHTMAIL_DATA"); env != "" { // separate profile, e.g. for testing
		dir = env
	}
	os.MkdirAll(filepath.Join(dir, "img"), 0o755)
	return dir, portable
}

func loadConfig(dir string, portable bool) (Config, error) {
	home, _ := os.UserHomeDir()
	save := filepath.Join(home, "Documents", "Lightmail")
	if portable {
		save = "Saved" // relative to the data folder, so it survives a new drive letter
	}
	c := Config{Host: "imap.gmail.com:993", SaveDir: save, SyncMinutes: 15, Density: "comfortable", Layout: "cards", Scale: 100, ReaderZoom: 100}
	var disk struct {
		*Config
		ProtectedPassword string `json:"protectedPassword,omitempty"`
	}
	disk.Config = &c
	if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		if err := json.Unmarshal(b, &disk); err != nil {
			return c, fmt.Errorf("read settings: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return c, err
	}
	c.passwordCipher = disk.ProtectedPassword
	hadPlainPassword := c.Password != ""
	if c.Password == "" && c.passwordCipher != "" {
		var err error
		c.Password, err = unprotectPassword(c.passwordCipher)
		if err != nil {
			c.PasswordError = "The saved password cannot be unlocked by this Windows account. Enter your app password again."
		} else {
			c.cipherPassword = c.Password
		}
	}
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "newsletter-reader", "config.json")); err == nil && c.User == "" {
		// Not signed in yet beside the Newsletters app: reuse its sign-in, not its folders.
		var old Config
		if json.Unmarshal(b, &old) == nil && old.User != "" {
			c.Host, c.User, c.Password = cmp.Or(old.Host, c.Host), old.User, old.Password
		}
	}
	if c.Password != "" && (hadPlainPassword || c.passwordCipher == "") {
		if err := saveStoredConfig(dir, &c); err != nil {
			return c, fmt.Errorf("protect saved password: %w", err)
		}
	}
	return c, nil
}

func saveConfig(dir string, c Config) error {
	return saveStoredConfig(dir, &c)
}

func saveStoredConfig(dir string, c *Config) error {
	cipher := c.passwordCipher
	if c.Password != "" && (cipher == "" || c.Password != c.cipherPassword) {
		var err error
		cipher, err = protectPassword(c.Password)
		if err != nil {
			return fmt.Errorf("protect password: %w", err)
		}
	}
	saved := *c
	saved.Password, saved.PasswordError = "", ""
	b, err := json.MarshalIndent(struct {
		Config
		ProtectedPassword string `json:"protectedPassword,omitempty"`
	}{saved, cipher}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "config.json")); err != nil {
		return err
	}
	c.passwordCipher, c.cipherPassword = cipher, c.Password
	return nil
}

// messages holds only header metadata, so listing a 50k-message folder scans
// a few hundred bytes per row. One row per Message-ID: Gmail shows a message
// with two labels in two folders, so message_labels has a row (with that
// folder's UID) per label. Bodies arrive on demand, compressed raw RFC 822.
// fts is contentless: it indexes the text without storing a second copy.
const messagesSchema = `CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT UNIQUE NOT NULL,
  from_name TEXT NOT NULL, from_addr TEXT NOT NULL, to_addrs TEXT NOT NULL, subject TEXT NOT NULL,
  date INTEGER NOT NULL, size INTEGER NOT NULL, read INTEGER NOT NULL DEFAULT 0, flagged INTEGER NOT NULL DEFAULT 0,
  to_recipients TEXT NOT NULL DEFAULT '[]', cc_recipients TEXT NOT NULL DEFAULT '[]', has_attachment INTEGER NOT NULL DEFAULT -1,
  in_reply_to TEXT NOT NULL DEFAULT '', thread INTEGER NOT NULL DEFAULT 0);`

const schema = `
PRAGMA journal_mode=WAL;
` + messagesSchema + `
CREATE INDEX IF NOT EXISTS messages_date ON messages(date);
CREATE INDEX IF NOT EXISTS messages_thread ON messages(thread);
CREATE INDEX IF NOT EXISTS messages_reply ON messages(in_reply_to);
CREATE INDEX IF NOT EXISTS messages_sender ON messages(from_addr);
CREATE INDEX IF NOT EXISTS messages_unchecked ON messages(id) WHERE has_attachment=-1;
CREATE TABLE IF NOT EXISTS bodies(id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE, raw BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS message_labels(
  message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE, label TEXT NOT NULL, uid INTEGER NOT NULL,
  PRIMARY KEY(message_id, label));
CREATE INDEX IF NOT EXISTS message_labels_uid ON message_labels(label, uid);
CREATE INDEX IF NOT EXISTS message_labels_label ON message_labels(label, message_id);
CREATE TABLE IF NOT EXISTS label_state(label TEXT PRIMARY KEY, uidvalidity INTEGER NOT NULL, last_uid INTEGER NOT NULL, modseq TEXT NOT NULL DEFAULT '0');
CREATE TABLE IF NOT EXISTS folders(name TEXT PRIMARY KEY, role TEXT NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(subject, from_name, from_addr, text, content='', contentless_delete=1);
CREATE TABLE IF NOT EXISTS pending_flags(
  message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE, flag TEXT NOT NULL, value INTEGER NOT NULL,
  PRIMARY KEY(message_id, flag));
`

type Store struct {
	db *sql.DB

	mu      sync.Mutex
	seq     uint64           // counts local changes
	touched map[int64]uint64 // message id -> seq of its latest local change
}

// touch records a local change to messages, before it is written, so a
// reconcile that read the server earlier knows its answer is stale for them.
func (s *Store) touch(ids ...int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	for _, id := range ids {
		s.touched[id] = s.seq
	}
}

// mark returns a point to compare later changes against. Older entries can't
// matter to this mark or any later one, so they are dropped.
func (s *Store) mark() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.touched)
	return s.seq
}

func (s *Store) changedSince(id int64, mark uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.touched[id] > mark
}

// Versions 2 and 3 migrate in place; older incompatible caches are rebuilt.
const schemaVersion = 6

func openStore(path string) (*Store, error) {
	// WAL lets the list read while a sync writes. Pragmas are per connection, so
	// they go in the DSN; immediate transactions take the write lock up front
	// and wait for it, rather than failing when two writers meet. With WAL,
	// synchronous=NORMAL (1) skips the disk flush per change: a power cut can lose
	// the last few changes but can't damage the file.
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=synchronous(1)&_pragma=mmap_size(268435456)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(4) // a reopened connection starts by parsing the schema again
	var v, tables int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	if v > schemaVersion {
		db.Close()
		return nil, fmt.Errorf("cache schema %d is newer than the supported version %d", v, schemaVersion)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&tables); err != nil {
		db.Close()
		return nil, err
	}
	if v == 2 {
		if err := migrateMetadata(db); err != nil {
			db.Close()
			return nil, err
		}
		v = 3
	}
	if v == 3 {
		if err := migrateThreads(db); err != nil {
			db.Close()
			return nil, err
		}
		v = 4
	}
	if v == 4 {
		if err := migrateMessageIDs(db); err != nil {
			db.Close()
			return nil, err
		}
		v = 5
	}
	if v == 5 {
		if err := migrateModSeq(db); err != nil {
			db.Close()
			return nil, err
		}
		v = 6
	}
	if v != schemaVersion && tables > 0 {
		db.Close()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("replace old cache: %w", err)
			}
		}
		return openStore(path)
	}
	if _, err := db.Exec(schema + fmt.Sprintf("PRAGMA user_version=%d;", schemaVersion)); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, touched: map[int64]uint64{}}, nil
}

// Keep cached bodies and pending mailbox changes while rebuilding the search index.
func migrateMetadata(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE messages ADD COLUMN to_recipients TEXT NOT NULL DEFAULT '[]';
		ALTER TABLE messages ADD COLUMN cc_recipients TEXT NOT NULL DEFAULT '[]';
		ALTER TABLE messages ADD COLUMN has_attachment INTEGER NOT NULL DEFAULT -1;
		DROP TABLE fts;
		CREATE VIRTUAL TABLE fts USING fts5(subject, from_name, from_addr, text, content='', contentless_delete=1);`); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT m.id,m.subject,m.from_name,m.from_addr,b.raw FROM messages m LEFT JOIN bodies b ON b.id=m.id`)
	if err != nil {
		return err
	}
	type entry struct {
		id                     int64
		subject, name, address string
		raw                    []byte
	}
	defer rows.Close()
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.subject, &e.name, &e.address, &e.raw); err != nil {
			rows.Close()
			return err
		}
		text := ""
		if e.raw != nil {
			raw, unpackErr := unpack(e.raw)
			m, parseErr := parseMsg(raw)
			if unpackErr == nil && parseErr == nil {
				text = m.Text
				to, _ := json.Marshal(m.ToAddrs)
				cc, _ := json.Marshal(m.CcAddrs)
				if _, err := tx.Exec(`UPDATE messages SET to_recipients=?,cc_recipients=?,has_attachment=? WHERE id=?`, string(to), string(cc), len(m.Attachments) > 0, e.id); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(`INSERT INTO fts(rowid,subject,from_name,from_addr,text) VALUES(?,?,?,?,?)`, e.id, e.subject, e.name, e.address, text); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if _, err := tx.Exec(`PRAGMA user_version=3`); err != nil {
		return err
	}
	return tx.Commit()
}

// migrateThreads adds conversations. Every message starts as its own thread,
// and each folder's headers are fetched again to learn what they reply to.
func migrateThreads(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE messages ADD COLUMN in_reply_to TEXT NOT NULL DEFAULT '';
		ALTER TABLE messages ADD COLUMN thread INTEGER NOT NULL DEFAULT 0;
		UPDATE messages SET thread=id;
		UPDATE label_state SET last_uid=0;
		PRAGMA user_version=4;`); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateMessageIDs(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ddl := strings.Replace(messagesSchema, "messages(", "messages_v5(", 1)
	if _, err := tx.Exec(ddl + `
		INSERT INTO messages_v5 SELECT * FROM messages;
		DROP TABLE messages;
		ALTER TABLE messages_v5 RENAME TO messages;
		UPDATE sqlite_sequence SET seq=max(seq, coalesce((SELECT max(thread) FROM messages),0)) WHERE name='messages';
		PRAGMA user_version=5;`); err != nil {
		return err
	}
	return tx.Commit()
}

func migrateModSeq(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE label_state ADD COLUMN modseq TEXT NOT NULL DEFAULT '0'; PRAGMA user_version=6;`); err != nil {
		return err
	}
	return tx.Commit()
}

var packers = sync.Pool{New: func() any { w, _ := flate.NewWriter(nil, flate.DefaultCompression); return w }}

func pack(b []byte) []byte {
	var out bytes.Buffer
	w := packers.Get().(*flate.Writer)
	w.Reset(&out)
	w.Write(b)
	w.Close()
	w.Reset(io.Discard)
	packers.Put(w)
	return out.Bytes()
}

func unpack(b []byte) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(b))
	defer r.Close()
	return io.ReadAll(r)
}

type Msg struct {
	ID            int64        `json:"id"`
	MessageID     string       `json:"-"`
	InReplyTo     string       `json:"-"`
	Count         int          `json:"count,omitempty"` // messages in the conversation, when the list is grouped
	FromName      string       `json:"fromName"`
	FromAddr      string       `json:"fromAddr"`
	To            string       `json:"to"` // display names of To and Cc, comma-separated
	ToAddrs       []string     `json:"toAddrs,omitempty"`
	CcAddrs       []string     `json:"ccAddrs,omitempty"`
	HasAttachment bool         `json:"hasAttachment"`
	Subject       string       `json:"subject"`
	Date          int64        `json:"date"`
	Size          int64        `json:"-"`
	Read          bool         `json:"read"`
	Flagged       bool         `json:"flagged"`
	HTML          string       `json:"html,omitempty"`
	Text          string       `json:"-"`
	Labels        []string     `json:"labels,omitempty"`      // filled by Open
	Attachments   []Attachment `json:"attachments,omitempty"` // filled by Open
	Blocked       int          `json:"blocked,omitempty"`     // remote images held back by Open
	ImagesAllowed bool         `json:"imagesAllowed"`
	Unsubscribe   string       `json:"unsubscribe,omitempty"` // List-Unsubscribe link, filled by Open
	OneClick      bool         `json:"oneClick,omitempty"`    // the sender takes a one-click POST (RFC 8058)

	attachmentUnknown bool // header-only fetches must preserve known attachment metadata
}

type Folder struct {
	Name   string `json:"name"`
	Role   string `json:"role"` // inbox, sent, drafts, trash, junk, all, archive, flagged, important or ""
	Total  int    `json:"total"`
	Unread int    `json:"unread"`
	Synced bool   `json:"synced"`
}

// insertHeader adds m (deduped by Message-ID) and records it at uid in label.
func insertHeader(tx execer, m *Msg, label string, uid uint32) error {
	to, _ := json.Marshal(m.ToAddrs)
	cc, _ := json.Marshal(m.CcAddrs)
	var attachment any = m.HasAttachment
	if m.attachmentUnknown {
		attachment = -1
	}
	res, err := tx.Exec(`INSERT INTO messages(message_id,from_name,from_addr,to_addrs,subject,date,size,read,flagged,to_recipients,cc_recipients,has_attachment)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(message_id) DO NOTHING`,
		m.MessageID, m.FromName, m.FromAddr, m.To, m.Subject, m.Date, m.Size, m.Read, m.Flagged, string(to), string(cc), attachment)
	if err != nil {
		return err
	}
	var id int64
	if n, _ := res.RowsAffected(); n == 1 {
		id, _ = res.LastInsertId()
		if _, err := tx.Exec(`INSERT INTO fts(rowid,subject,from_name,from_addr,text) VALUES(?,?,?,?,'')`, id, m.Subject, m.FromName, m.FromAddr); err != nil {
			return err
		}
	} else {
		if err := tx.QueryRow(`UPDATE messages SET to_recipients=?2,cc_recipients=?3,
			has_attachment=CASE WHEN ?4=-1 THEN has_attachment ELSE ?4 END
			WHERE message_id=?1 RETURNING id`, m.MessageID, string(to), string(cc), attachment).Scan(&id); err != nil {
			return err
		}
	}
	if err := linkThread(tx, id, m.MessageID, m.InReplyTo); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO message_labels VALUES(?,?,?) ON CONFLICT(message_id,label) DO UPDATE SET uid=excluded.uid`, id, label, uid)
	return err
}

// linkThread puts message id in its parent's conversation, and pulls in replies
// that arrived before it. Threads follow In-Reply-To, so a reply whose parent
// isn't in any synced folder starts a conversation of its own.
// ponytail: In-Reply-To chains only; Gmail's X-GM-THRID would also join those, once go-imap can fetch it.
func linkThread(tx execer, id int64, messageID, inReplyTo string) error {
	var t int64
	if err := tx.QueryRow(`UPDATE messages SET in_reply_to=?2, thread=CASE thread WHEN 0 THEN id ELSE thread END
		WHERE id=?1 RETURNING thread`, id, inReplyTo).Scan(&t); err != nil {
		return err
	}
	var parent int64
	if inReplyTo != "" {
		if err := tx.QueryRow(`SELECT thread FROM messages WHERE message_id=? AND thread<>0`, inReplyTo).Scan(&parent); err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	if parent != 0 && parent != t {
		if _, err := tx.Exec(`UPDATE messages SET thread=? WHERE thread=?`, parent, t); err != nil {
			return err
		}
		t = parent
	}
	_, err := tx.Exec(`UPDATE messages SET thread=?1 WHERE thread IN
		(SELECT thread FROM messages WHERE in_reply_to=?2 AND thread NOT IN (0, ?1))`, t, messageID)
	return err
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

// preparedTx parses each distinct statement once, which is half the cost of a header.
type preparedTx struct {
	*sql.Tx
	stmts map[string]*sql.Stmt
}

func (p preparedTx) prepare(q string) (*sql.Stmt, error) {
	st := p.stmts[q]
	if st == nil {
		var err error
		if st, err = p.Tx.Prepare(q); err != nil {
			return nil, err
		}
		p.stmts[q] = st
	}
	return st, nil
}

func (p preparedTx) Exec(q string, args ...any) (sql.Result, error) {
	st, err := p.prepare(q)
	if err != nil {
		return nil, err
	}
	return st.Exec(args...)
}

func (p preparedTx) QueryRow(q string, args ...any) *sql.Row {
	st, err := p.prepare(q)
	if err != nil {
		return p.Tx.QueryRow(q, args...) // reports the same error
	}
	return st.QueryRow(args...)
}

// setBody caches the raw message found at uid in label and indexes its text.
func (s *Store) setBody(label string, uid uint32, raw []byte) (int64, error) {
	id, _, err := s.setBodyParsed(label, uid, 0, raw)
	return id, err
}

func (s *Store) setBodyParsed(label string, uid, validity uint32, raw []byte) (int64, *Msg, error) {
	m, parseErr := parseMsg(raw)
	var bodyText string
	var to, cc []byte
	if parseErr == nil {
		bodyText = m.Text
		to, _ = json.Marshal(m.ToAddrs)
		cc, _ = json.Marshal(m.CcAddrs)
	} else {
		m = nil
	}
	compressed := pack(raw)
	tx, err := s.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	var id int64
	var subject, from, address string
	err = tx.QueryRow(`SELECT m.id,m.subject,m.from_name,m.from_addr FROM message_labels l JOIN messages m ON m.id=l.message_id
		WHERE l.label=?1 AND l.uid=?2 AND (?3=0 OR EXISTS(SELECT 1 FROM label_state WHERE label=?1 AND uidvalidity=?3))`,
		label, uid, validity).Scan(&id, &subject, &from, &address)
	if err != nil {
		return 0, nil, err
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT OR REPLACE INTO bodies VALUES(?,?)`, []any{id, compressed}},
		{`DELETE FROM fts WHERE rowid=?`, []any{id}},
		{`INSERT INTO fts(rowid,subject,from_name,from_addr,text) VALUES(?,?,?,?,?)`, []any{id, subject, from, address, bodyText}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return 0, nil, err
		}
	}
	if m != nil {
		if _, err := tx.Exec(`UPDATE messages SET to_recipients=?,cc_recipients=?,has_attachment=? WHERE id=?`, string(to), string(cc), len(m.Attachments) > 0, id); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return id, m, nil
}

// body returns the cached raw message, or nil if it hasn't been downloaded.
func (s *Store) body(id int64) ([]byte, error) {
	b, err := s.packedBody(id)
	if b == nil || err != nil {
		return nil, err
	}
	return unpack(b)
}

func (s *Store) packedBody(id int64) ([]byte, error) {
	var b []byte
	err := s.db.QueryRow(`SELECT raw FROM bodies WHERE id=?`, id).Scan(&b)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return b, err
}

// location returns one folder and UID where message id lives on the server.
func (s *Store) location(id int64) (label string, uid uint32, err error) {
	label, uid, _, err = s.bodyLocation(id)
	return
}

func (s *Store) bodyLocation(id int64) (label string, uid, validity uint32, err error) {
	err = s.db.QueryRow(`SELECT l.label,l.uid,coalesce(st.uidvalidity,0)
		FROM message_labels l LEFT JOIN label_state st ON st.label=l.label
		WHERE l.message_id=? ORDER BY l.label LIMIT 1`, id).Scan(&label, &uid, &validity)
	if err == sql.ErrNoRows {
		err = fmt.Errorf("message %d is no longer on the server", id)
	}
	return
}

func (s *Store) labelsOf(id int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT label FROM message_labels WHERE message_id=? ORDER BY label`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var l string
		rows.Scan(&l)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) labelState(label string) (validity, lastUID uint32) {
	s.db.QueryRow(`SELECT uidvalidity,last_uid FROM label_state WHERE label=?`, label).Scan(&validity, &lastUID)
	return
}

func (s *Store) syncState(label string) (validity, lastUID uint32, modSeq uint64, err error) {
	err = s.db.QueryRow(`SELECT uidvalidity,last_uid,modseq FROM label_state WHERE label=?`, label).Scan(&validity, &lastUID, &modSeq)
	if err == sql.ErrNoRows {
		err = nil
	}
	return
}

func setLabelState(tx *sql.Tx, label string, validity, lastUID uint32) error {
	_, err := tx.Exec(`INSERT INTO label_state(label,uidvalidity,last_uid) VALUES(?,?,?)
		ON CONFLICT(label) DO UPDATE SET uidvalidity=excluded.uidvalidity,last_uid=excluded.last_uid,
		modseq=CASE WHEN uidvalidity=excluded.uidvalidity THEN modseq ELSE '0' END`, label, validity, lastUID)
	return err
}

// setFolders replaces the folder list with what the server reported.
func (s *Store) setFolders(fs []Folder) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM folders`); err != nil {
		return err
	}
	for _, f := range fs {
		if _, err := tx.Exec(`INSERT INTO folders VALUES(?,?)`, f.Name, f.Role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// roleFolder returns the server folder with a special-use role, or "".
func (s *Store) roleFolder(role string) string {
	var name string
	s.db.QueryRow(`SELECT name FROM folders WHERE role=? ORDER BY name LIMIT 1`, role).Scan(&name)
	return name
}

// prune drops everything about folders no longer synced (unticked, or gone
// from the server), then messages left in no folder at all.
func (s *Store) prune(live []string) error {
	keep, _ := json.Marshal(append([]string{}, live...))
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM message_labels WHERE label NOT IN (SELECT value FROM json_each(?))`,
		`DELETE FROM label_state WHERE label NOT IN (SELECT value FROM json_each(?))`,
	} {
		if _, err := tx.Exec(q, string(keep)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`
		DELETE FROM fts WHERE rowid IN (SELECT id FROM messages m WHERE NOT EXISTS(SELECT 1 FROM message_labels l WHERE l.message_id=m.id));
		DELETE FROM messages WHERE NOT EXISTS(SELECT 1 FROM message_labels l WHERE l.message_id=messages.id);`); err != nil {
		return err
	}
	return tx.Commit()
}

type Query struct {
	Label      string `json:"label"`
	Sender     string `json:"sender"`
	Search     string `json:"search"`
	Sort       string `json:"sort"`
	Offset     int    `json:"offset"`
	BeforeDate int64  `json:"beforeDate"`
	BeforeID   int64  `json:"beforeId"`
	After      *Msg   `json:"after,omitempty"`
	Limit      int    `json:"limit"`   // rows wanted; at least pageSize, so a reload can keep everything already shown
	Threads    bool   `json:"threads"` // one row per conversation
}

// sortCols maps the column names in Query.Sort to SQL; Sort is "col:dir,..."
// in priority order, e.g. "sender:asc,date:desc". Unknown parts are dropped.
type sortColumn struct {
	expr  string
	value func(*Msg) any
}

var sortCols = map[string]sortColumn{
	"date":    {"m.date", func(m *Msg) any { return m.Date }},
	"sender":  {"coalesce(nullif(m.from_name,''),m.from_addr) COLLATE NOCASE", func(m *Msg) any { return cmp.Or(m.FromName, m.FromAddr) }},
	"subject": {"m.subject COLLATE NOCASE", func(m *Msg) any { return m.Subject }},
	"unread":  {"m.read=0", func(m *Msg) any { return !m.Read }},
	"star":    {"m.flagged", func(m *Msg) any { return m.Flagged }},
}

type sortKey struct {
	sortColumn
	desc bool
}

func listSort(sort string, grouped bool) []sortKey {
	var keys []sortKey
	seen := map[string]bool{}
	dateDesc := true
	for _, t := range strings.Split(sort, ",") {
		col, dir, _ := strings.Cut(t, ":")
		column, ok := sortCols[col]
		if !ok || seen[col] {
			continue
		}
		seen[col] = true
		if grouped && (col == "unread" || col == "star") {
			column.expr = "r." + strings.TrimPrefix(column.expr, "m.")
		}
		desc := dir == "desc"
		keys = append(keys, sortKey{column, desc})
		if col == "date" {
			dateDesc = desc
		}
	}
	if !seen["date"] {
		keys = append(keys, sortKey{sortCols["date"], true})
	}
	return append(keys, sortKey{sortColumn{"m.id", func(m *Msg) any { return m.ID }}, dateDesc})
}

func orderBy(keys []sortKey) string {
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		dir := " ASC"
		if k.desc {
			dir = " DESC"
		}
		parts = append(parts, k.expr+dir)
	}
	return strings.Join(parts, ", ")
}

func afterRow(keys []sortKey, m *Msg, args []any) (string, []any) {
	if len(keys) == 2 {
		op := ">"
		if keys[0].desc {
			op = "<"
		}
		return "(m.date,m.id)" + op + "(?,?)", append(args, m.Date, m.ID)
	}
	var parts []string
	prefix := ""
	for _, k := range keys {
		marker := fmt.Sprintf("?%d", len(args)+1)
		op := ">"
		if k.desc {
			op = "<"
		}
		expr := "(" + k.expr + ")"
		parts = append(parts, prefix+expr+op+marker)
		prefix += expr + "=" + marker + " AND "
		args = append(args, k.value(m))
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// ftsQuery turns free text into an FTS5 prefix-AND query that can't syntax-error.
func ftsQuery(s string) string {
	var parts []string
	for _, t := range strings.Fields(s) {
		parts = append(parts, `"`+strings.ReplaceAll(t, `"`, `""`)+`"*`)
	}
	return strings.Join(parts, " ")
}

// live is true for message m outside Trash and Spam.
const live = `EXISTS(SELECT 1 FROM message_labels l LEFT JOIN folders f ON f.name=l.label
	WHERE l.message_id=m.id AND coalesce(f.role,'') NOT IN ('trash','junk'))`

// where builds the shared filter for List and Senders. No label means all
// mail: everything outside Trash and Spam.
func where(label, sender, search string, lookupLabel bool) (string, []any) {
	w, args := "", []any{}
	if label != "" {
		if lookupLabel {
			w = "EXISTS(SELECT 1 FROM message_labels l WHERE l.message_id=m.id AND l.label=?)"
		} else {
			w = "m.id IN (SELECT message_id FROM message_labels WHERE label=?)"
		}
		args = append(args, label)
	} else {
		w = live
	}
	if sender != "" {
		w += " AND m.from_addr=?"
		args = append(args, sender)
	}
	if q := ftsQuery(search); q != "" {
		w += " AND m.id IN (SELECT rowid FROM fts WHERE fts MATCH ?)"
		args = append(args, q)
	}
	return w, args
}

const pageSize = 100

const msgCols = `m.id,m.from_name,m.from_addr,m.to_addrs,m.subject,m.date,m.read,m.flagged,m.to_recipients,m.cc_recipients,m.has_attachment>0`

func scanMsg(row interface{ Scan(...any) error }, m *Msg, extra ...any) error {
	var to, cc string
	if err := row.Scan(append([]any{&m.ID, &m.FromName, &m.FromAddr, &m.To, &m.Subject, &m.Date, &m.Read, &m.Flagged, &to, &cc, &m.HasAttachment}, extra...)...); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(to), &m.ToAddrs); err != nil {
		return err
	}
	return json.Unmarshal([]byte(cc), &m.CcAddrs)
}

// liveSet is the same as live, but faster when most of the mail has to be checked.
const liveSet = `m.id IN (SELECT message_id FROM message_labels
	WHERE label NOT IN (SELECT name FROM folders WHERE role IN ('trash','junk')))`

// threadRows groups the filtered messages by conversation: the newest match
// stands for each, unread if any match is, starred if any is. Count spans the
// whole conversation outside Trash and Spam, as in Gmail.
const threadRows = `SELECT m.id, min(m.read) OVER p read, max(m.flagged) OVER p flagged,
	row_number() OVER (PARTITION BY m.thread ORDER BY m.date DESC, m.id DESC) rn
	FROM messages m WHERE %s WINDOW p AS (PARTITION BY m.thread)`

func (s *Store) List(q Query) ([]Msg, error) {
	keys := listSort(q.Sort, q.Threads)
	w, args := where(q.Label, q.Sender, q.Search, !q.Threads && keys[0].expr == "m.date")
	from, cols := `messages m`, msgCols
	if q.Threads {
		read, flagged := "r.read", "r.flagged"
		if len(keys) == 2 && q.Sender == "" && ftsQuery(q.Search) == "" {
			// By date alone: walk the date index and stop after a page, rather than group everything first.
			w, _ = where(q.Label, "", "", true)
			w = strings.ReplaceAll(w, "?", "?1")
			match := `EXISTS(SELECT 1 FROM messages n WHERE n.thread=m.thread AND ` + strings.ReplaceAll(w, "m.id", "n.id") + ` AND `
			read, flagged = "NOT "+match+"n.read=0)", match+"n.flagged=1)"
			w += " AND NOT " + match + "(n.date,n.id)>(m.date,m.id))"
		} else {
			from += ` JOIN (` + fmt.Sprintf(threadRows, w) + `) r ON r.id=m.id`
			w = "r.rn=1"
		}
		cols = `m.id,m.from_name,m.from_addr,m.to_addrs,m.subject,m.date,` + read + `,` + flagged + `,m.to_recipients,m.cc_recipients,m.has_attachment>0,
			(SELECT count(*) FROM messages t WHERE t.thread=m.thread AND ` + strings.ReplaceAll(live, "m.id", "t.id") + `)`
	}
	offset := q.Offset
	after := q.After
	if (after == nil || after.ID <= 0) && q.BeforeID > 0 && (q.Sort == "" || q.Sort == "date:desc") {
		after = &Msg{ID: q.BeforeID, Date: q.BeforeDate}
	}
	if after != nil && after.ID > 0 {
		var next string
		next, args = afterRow(keys, after, args)
		w += " AND " + next
		offset = 0
	}
	limit := min(max(q.Limit, pageSize), 5000)
	rows, err := s.db.Query(`SELECT `+cols+` FROM `+from+` WHERE `+w+` ORDER BY `+orderBy(keys)+` LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Msg{}
	for rows.Next() {
		var m Msg
		var extra []any
		if q.Threads {
			extra = []any{&m.Count}
		}
		if err := scanMsg(rows, &m, extra...); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Thread returns message id's conversation, oldest first: everything outside
// Trash and Spam, and id itself wherever it is.
func (s *Store) Thread(id int64) ([]Msg, error) {
	rows, err := s.db.Query(`SELECT `+msgCols+` FROM messages m WHERE m.thread=(SELECT thread FROM messages WHERE id=?1)
		AND (m.id=?1 OR `+live+`) ORDER BY m.date, m.id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Msg{}
	for rows.Next() {
		var m Msg
		if err := scanMsg(rows, &m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ThreadMembers widens ids to every message in their conversations that is in
// label (or, with no label, outside Trash and Spam), so an action on a grouped
// row reaches the whole conversation there. A message outside label is left
// out, since actions take messages out of label.
func (s *Store) ThreadMembers(ids []int64, label string) ([]int64, error) {
	w, args := where(label, "", "", true)
	j, _ := json.Marshal(ids)
	rows, err := s.db.Query(`SELECT m.id FROM messages m WHERE m.thread IN (SELECT thread FROM messages WHERE id IN (SELECT value FROM json_each(?)))
		AND `+w+` ORDER BY m.date DESC, m.id DESC`, append([]any{string(j)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

type Count struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Total  int    `json:"total"`
	Unread int    `json:"unread"`
}

func (s *Store) Senders(label string) ([]Count, error) {
	w, args := where(label, "", "", false)
	if label == "" {
		w = liveSet
	}
	rows, err := s.db.Query(`SELECT from_addr, max(from_name), count(*), sum(read=0) FROM messages m WHERE `+w+
		` GROUP BY from_addr ORDER BY 2 COLLATE NOCASE, from_addr`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Count{}
	for rows.Next() {
		var c Count
		if err := rows.Scan(&c.Key, &c.Name, &c.Total, &c.Unread); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Folders returns every server folder with local message counts.
func (s *Store) Folders() ([]Folder, error) {
	// Totals come from the label index alone; only unread messages are looked up.
	rows, err := s.db.Query(`SELECT f.name, f.role, (SELECT count(*) FROM message_labels WHERE label=f.name), coalesce(u.n,0)
		FROM folders f LEFT JOIN (SELECT l.label, count(*) n FROM messages m CROSS JOIN message_labels l ON l.message_id=m.id
			WHERE m.read=0 GROUP BY l.label) u ON u.label=f.name
		ORDER BY f.name COLLATE NOCASE, f.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Folder{}
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.Name, &f.Role, &f.Total, &f.Unread); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) Get(id int64) (Msg, error) {
	var m Msg
	err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages m WHERE m.id=?`, id), &m)
	return m, err
}

var flagCols = map[string]string{`\Seen`: "read", `\Flagged`: "flagged"}

// setFlag changes read or starred here and queues the change for the server.
func (s *Store) setFlag(id int64, flag string, value bool) error {
	return s.setFlags([]int64{id}, flag, value)
}

func (s *Store) setFlags(ids []int64, flag string, value bool) error {
	col, ok := flagCols[flag]
	if !ok {
		return fmt.Errorf("unknown flag %s", flag)
	}
	if len(ids) == 0 {
		return nil
	}
	s.touch(ids...)
	j, _ := json.Marshal(ids)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE messages SET `+col+`=? WHERE id IN (SELECT value FROM json_each(?))`, value, string(j)); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO pending_flags SELECT value,?2,?3 FROM json_each(?1)
		WHERE true ON CONFLICT DO UPDATE SET value=excluded.value`, string(j), flag, value); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) folderRole(name string) string {
	var role string
	s.db.QueryRow(`SELECT role FROM folders WHERE name=?`, name).Scan(&role)
	return role
}

// renameLabel moves old, and everything nested under old/, to the new name.
func (s *Store) renameLabel(old, name string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range []struct{ table, col string }{{"message_labels", "label"}, {"label_state", "label"}, {"folders", "name"}} {
		q := fmt.Sprintf(`UPDATE %[1]s SET %[2]s = ?2 || substr(%[2]s, length(?1)+1)
			WHERE %[2]s = ?1 OR substr(%[2]s, 1, length(?1)+1) = ?1 || '/'`, t.table, t.col)
		if _, err := tx.Exec(q, old, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}
