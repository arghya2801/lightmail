package main

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"
)

// App is the whole frontend API; every exported method is bound to JS.
type App struct {
	ctx          context.Context
	dir          string
	store        *Store
	mu           sync.Mutex // guards cfg
	cfg          Config
	syncing      sync.Mutex
	fullPending  atomic.Bool
	inboxPending atomic.Bool
	dial         func() (*imapclient.Client, error) // swapped in tests

	connMu   sync.Mutex // guards conn, the connection for clicks (open, move, flags)
	conn     *session
	connUsed int64 // Unix time; the wall clock, so sleep counts

	prefetching atomic.Int64 // number of the newest Prefetch call
	viewing     atomic.Value // the folder opened last
	labelLocks  sync.Map     // folder to *sync.Mutex, so two syncs never work on one folder

	statusMu sync.Mutex
	status   SyncStatus // last one emitted

	idleMu       sync.Mutex
	idle         *imapclient.Client // the Inbox watch connection, closed to restart it
	dialIdle     func(*imapclient.Options) (*imapclient.Client, error)
	inboxChanged func() // what a change in the Inbox triggers; Sync, or a counter in tests
}

func NewApp(dir string, portable bool, store *Store) (*App, error) {
	c, err := loadConfig(dir, portable)
	if err != nil {
		return nil, err
	}
	if err := bindCacheAccount(dir, c); err != nil {
		return nil, err
	}
	a := &App{dir: dir, store: store, cfg: c}
	a.dial = func() (*imapclient.Client, error) { return dial(a.config(), clientOpts) }
	a.dialIdle = func(o *imapclient.Options) (*imapclient.Client, error) { return dial(a.config(), o) }
	a.inboxChanged = a.syncInbox
	return a, nil
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go func() {
		sweepImages(a.dir, imageTTL)
		os.RemoveAll(openDir()) // files still open in a viewer stay until next time
	}()
	go a.watchInbox()
	go a.wakeSnoozed()
	go a.keepWarm()
	go func() {
		a.firstSync()
		for {
			m := max(a.config().SyncMinutes, 1)
			time.Sleep(time.Duration(min(m, 24*60)) * time.Minute)
			a.Sync()
		}
	}()
}

// firstSync is the sync at launch: just the Inbox, or everything on a new
// profile. Other folders sync when opened.
func (a *App) firstSync() {
	if slices.Contains(a.config().Labels, a.store.roleFolder("inbox")) {
		a.syncInbox()
	} else {
		a.Sync()
	}
}

// keepWarm signs in ahead of the first click and keeps that connection from
// going idle, so opening a folder doesn't wait for a new one.
func (a *App) keepWarm() {
	noop := func(ss *session) error { return ss.cl.Noop().Wait() }
	for open := a.config().Password != ""; ; {
		if open {
			if err := a.imap(noop); err != nil {
				log.Printf("keep connection open: %v", err)
			}
		}
		time.Sleep(45 * time.Second)
		a.connMu.Lock()
		open = a.conn != nil // once lost, the next click signs in again
		a.connMu.Unlock()
	}
}

func (a *App) config() Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg
}

func (a *App) GetConfig() Config { return a.config() }

// saveDir resolves a relative save folder (portable mode) against the data folder.
func (a *App) saveDir() string {
	d := a.config().SaveDir
	if !filepath.IsAbs(d) {
		d = filepath.Join(a.dir, d)
	}
	return d
}

// dialogDir is where file dialogs start: Windows refuses to open one in a
// folder that doesn't exist yet, and "" lets it pick.
func (a *App) dialogDir() string {
	if d := a.saveDir(); isDir(d) {
		return d
	}
	return ""
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func cmpHost(host string) string {
	if host == "" {
		return "imap.gmail.com:993"
	}
	return host
}

func bindCacheAccount(dir string, c Config) error {
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "cache-account")
	account := strings.ToLower(strings.TrimSpace(c.User))
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(cmpHost(c.Host))+"\x00"+account)))
	owner, err := os.ReadFile(path)
	if err == nil {
		if string(owner) != key {
			return errors.New("this cache belongs to another mail account; use a separate LIGHTMAIL_DATA profile")
		}
		return nil
	}
	if !os.IsNotExist(err) || account == "" {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return bindCacheAccount(dir, c)
	}
	if err != nil {
		return err
	}
	if _, err := f.WriteString(key); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (a *App) SaveConfig(c Config) error {
	if c.Host == "" {
		c.Host = "imap.gmail.com:993"
	}
	a.mu.Lock()
	hasMail := false
	if a.store != nil {
		if err := a.store.db.QueryRow("SELECT EXISTS(SELECT 1 FROM messages) OR EXISTS(SELECT 1 FROM label_state)").Scan(&hasMail); err != nil {
			a.mu.Unlock()
			return err
		}
	}
	if a.cfg.User != "" && (!strings.EqualFold(strings.TrimSpace(a.cfg.User), strings.TrimSpace(c.User)) ||
		!strings.EqualFold(cmpHost(a.cfg.Host), cmpHost(c.Host))) {
		// A mistyped address never signed in, so it left nothing behind and can be corrected.
		if a.store == nil || hasMail || !a.syncing.TryLock() {
			a.mu.Unlock()
			return errors.New("use a separate LIGHTMAIL_DATA profile for a different mail account")
		}
		defer a.syncing.Unlock()
		if err := os.Remove(filepath.Join(a.dir, "cache-account")); err != nil && !os.IsNotExist(err) {
			a.mu.Unlock()
			return err
		}
	} else if a.cfg.User == "" && hasMail {
		a.mu.Unlock()
		return errors.New("this profile contains unassigned mail; use a separate LIGHTMAIL_DATA profile")
	}
	if err := bindCacheAccount(a.dir, c); err != nil {
		a.mu.Unlock()
		return err
	}
	c.PasswordError = ""
	if c.Password != "" && c.Password == a.cfg.Password {
		c.passwordCipher, c.cipherPassword = a.cfg.passwordCipher, a.cfg.cipherPassword
	}
	c.Snoozed = a.cfg.Snoozed // Settings holds a copy from when it opened
	if err := saveStoredConfig(a.dir, &c); err != nil {
		a.mu.Unlock()
		return err
	}
	a.cfg = c
	a.mu.Unlock()
	a.dropConn() // the account may have changed
	a.dropIdle()
	return nil
}

// SetAppearance saves only the display settings, so unsaved account edits stay unsaved.
func (a *App) SetAppearance(density, layout string, scale int) error {
	if density != "compact" {
		density = "comfortable"
	}
	if layout != "table" {
		layout = "cards"
	}
	scale = min(max(scale, 80), 150)
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	c.Density, c.Layout, c.Scale = density, layout, scale
	if err := saveStoredConfig(a.dir, &c); err != nil {
		return err
	}
	a.cfg = c
	return nil
}

func (a *App) SetReaderZoom(zoom int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	c.ReaderZoom = min(max(zoom, 50), 200)
	if err := saveStoredConfig(a.dir, &c); err != nil {
		return err
	}
	a.cfg = c
	return nil
}

type ServerFolder struct {
	Name    string `json:"name"`
	Default bool   `json:"default"` // ticked unless the user says otherwise
}

// ServerFolders lists the account's folders for the Settings picker. It signs in
// with the address and password being edited, so nothing is saved until Save.
func (a *App) ServerFolders(user, password string) ([]ServerFolder, error) {
	c := a.config()
	c.User, c.Password = user, password
	if c.Host == "" {
		c.Host = "imap.gmail.com:993"
	}
	cl, err := dial(c, clientOpts)
	if err != nil {
		return nil, err
	}
	defer cl.Logout()
	fs, err := listFolders(cl)
	if err != nil {
		return nil, err
	}
	var out []ServerFolder
	for _, f := range fs {
		out = append(out, ServerFolder{f.Name, defaultSynced(f)})
	}
	return out, nil
}

func (a *App) ChooseSaveDir() (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{Title: "Folder for saved emails", DefaultDirectory: a.dialogDir()})
}

// imap runs f on the shared connection for user actions, dialing when there is
// none. A dropped connection (Gmail closes idle ones) is redialed once; a
// server refusal (NO/BAD) is returned as is. One unused for a minute is
// replaced first: after sleep or a network change it may be dead without saying so.
func (a *App) imap(f func(*session) error) error {
	return a.imapRun(f, true)
}

func (a *App) imapWrite(f func(*session) error) error {
	return a.imapRun(f, false)
}

func (a *App) imapRun(f func(*session) error, retry bool) error {
	a.connMu.Lock()
	defer a.connMu.Unlock()
	defer func() { a.connUsed = time.Now().Unix() }()
	if a.conn != nil && time.Now().Unix()-a.connUsed > 60 {
		a.conn.cl.Close()
		a.conn = nil
	}
	for try := 0; ; try++ {
		if a.conn != nil {
			select {
			case <-a.conn.cl.Closed(): // while idle, so nothing was sent on it
				a.conn = nil
			default:
			}
		}
		if a.conn == nil {
			cl, err := a.dial()
			if err != nil {
				return err
			}
			a.conn = &session{cl: cl}
		}
		err := f(a.conn)
		var refused *imap.Error
		if err == nil || errors.As(err, &refused) {
			return err
		}
		a.conn.cl.Close()
		a.conn = nil
		if !retry || try == 1 {
			return err
		}
	}
}

func (a *App) dropConn() {
	a.connMu.Lock()
	defer a.connMu.Unlock()
	if a.conn != nil {
		a.conn.cl.Close()
		a.conn = nil
	}
}

// watchInbox holds an IDLE connection on the Inbox and syncs as soon as the
// server reports a change, so new mail arrives in seconds rather than at the
// next poll. Other folders still sync on the timer.
func (a *App) watchInbox() {
	for {
		if err := a.idleInbox(); err != nil {
			log.Printf("inbox watch: %v", err)
		}
		time.Sleep(time.Minute) // offline, no account yet, or settings changed: try again soon
	}
}

// idleInbox runs one IDLE session until the connection ends.
func (a *App) idleInbox() error {
	c := a.config()
	inbox := a.store.roleFolder("inbox")
	if c.Password == "" || inbox == "" || !slices.Contains(c.Labels, inbox) {
		return nil
	}
	changed := make(chan struct{}, 1)
	poke := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	opts := *clientOpts
	opts.UnilateralDataHandler = &imapclient.UnilateralDataHandler{
		Expunge: func(uint32) { poke() },
		Mailbox: func(d *imapclient.UnilateralDataMailbox) {
			if d.NumMessages != nil {
				poke()
			}
		},
		Fetch: func(m *imapclient.FetchMessageData) { m.Collect(); poke() }, // read/star changed elsewhere
	}
	cl, err := a.dialIdle(&opts)
	if err != nil {
		return err
	}
	a.idleMu.Lock()
	a.idle = cl
	a.idleMu.Unlock()
	defer cl.Close()
	if _, err := cl.Select(inbox, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return err
	}
	poke() // for mail that arrived while nothing was watching
	for {
		idle, err := cl.Idle()
		if err != nil {
			return err
		}
		ended := make(chan error, 1)
		go func() { ended <- idle.Wait() }()
		select {
		case err := <-ended: // connection dropped or closed by dropIdle
			return err
		case <-changed:
		}
		stalled := time.AfterFunc(stallTimeout, func() { cl.Close() })
		if err := idle.Close(); err != nil {
			return err
		}
		if err := <-ended; err != nil {
			return err
		}
		stalled.Stop()
		a.inboxChanged()
	}
}

func (a *App) dropIdle() {
	a.idleMu.Lock()
	defer a.idleMu.Unlock()
	if a.idle != nil {
		a.idle.Close()
		a.idle = nil
	}
}

type SyncStatus struct {
	Running bool   `json:"running"`
	Label   string `json:"label"`
	Count   int    `json:"count"`
	Error   string `json:"error"`
}

func (a *App) emit(s SyncStatus) {
	a.statusMu.Lock()
	a.status = s
	a.statusMu.Unlock()
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "sync", s)
	}
}

// GetSyncStatus returns the last sync status, for a page that missed the event.
func (a *App) GetSyncStatus() SyncStatus {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	return a.status
}

func (a *App) Sync() {
	a.fullPending.Store(true)
	a.runSync()
}

func (a *App) syncInbox() {
	a.inboxPending.Store(true)
	a.runSync()
}

func (a *App) runSync() {
	for a.syncing.TryLock() {
		full, inbox := a.fullPending.Swap(false), a.inboxPending.Swap(false)
		if full || inbox {
			c := a.config()
			if len(c.Labels) != 0 && c.Password != "" {
				a.emit(SyncStatus{Running: true})
				a.pushFlags()
				var err error
				if full {
					err = a.syncAll(c.Labels)
				} else {
					err = a.syncOnlyInbox(c.Labels)
				}
				if err != nil {
					a.emit(SyncStatus{Error: err.Error()})
				}
			}
		}
		a.syncing.Unlock()
		if !a.fullPending.Load() && !a.inboxPending.Load() {
			return
		}
	}
}

// syncLabel syncs one folder, after any other sync of it has finished.
func (a *App) syncLabel(ss *session, label string, progress func(int)) error {
	mu := a.labelLock(label)
	mu.Lock()
	defer mu.Unlock()
	return a.store.syncLabel(ss, label, progress, a.dial)
}

func (a *App) labelLock(label string) *sync.Mutex {
	mu, _ := a.labelLocks.LoadOrStore(label, &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// SyncFolder brings a folder up to date when it's opened.
func (a *App) SyncFolder(label string) {
	a.viewing.Store(label)
	a.prefetching.Add(1) // the previous folder's downloads can stop
	if c := a.config(); c.Password != "" && slices.Contains(c.Labels, label) {
		go a.syncFolder(label)
	}
}

func (a *App) syncFolder(label string) {
	mu := a.labelLock(label)
	if !mu.TryLock() {
		return // already syncing
	}
	defer mu.Unlock()
	started, count := false, 0
	run := func(ss *session) error {
		if a.viewing.Load() != label {
			return nil // another folder was opened while this one waited
		}
		started = true
		a.emit(SyncStatus{Running: true, Label: label})
		return a.store.syncLabel(ss, label, func(n int) {
			count = n
			a.emit(SyncStatus{Running: true, Label: label, Count: n})
		}, a.dial)
	}
	validity, _, checkpoint, err := a.store.syncState(label)
	if err == nil && validity != 0 && checkpoint != 0 {
		err = a.imap(run)
	} else if err == nil { // a first sync can be long, so clicks keep their own connection
		var cl *imapclient.Client
		if cl, err = a.dial(); err == nil {
			ss := &session{cl: cl}
			err = run(ss)
			ss.cl.Logout()
		}
	}
	if err != nil {
		a.emit(SyncStatus{Error: fmt.Sprintf("%s: %v", label, err)})
	} else if started {
		a.emit(SyncStatus{Count: count})
	}
}

func (a *App) syncOnlyInbox(labels []string) error {
	inbox := a.store.roleFolder("inbox")
	if inbox == "" || !slices.Contains(labels, inbox) {
		a.emit(SyncStatus{})
		return nil
	}
	cl, err := a.dial()
	if err != nil {
		return err
	}
	ss := &session{cl: cl}
	defer func() { ss.cl.Logout() }()
	count := 0
	err = a.syncLabel(ss, inbox, func(n int) { count = n })
	if err == nil {
		a.emit(SyncStatus{Count: count})
		if err := a.store.prefetchBodies(ss, inbox, prefetchInbox); err != nil {
			log.Printf("prefetch: %v", err)
		}
	}
	return err
}

// syncAll runs one sync on its own connection, so clicks never wait behind it.
func (a *App) syncAll(labels []string) error {
	cl, err := a.dial()
	if err != nil {
		return err
	}
	ss := &session{cl: cl}
	defer func() { ss.cl.Logout() }()
	folders, err := listFolders(cl)
	if err != nil {
		return err
	}
	if err := a.store.setFolders(folders); err != nil {
		return err
	}
	picked := make(map[string]bool, len(labels))
	for _, name := range labels {
		picked[name] = true
	}
	var live []string
	for _, f := range folders {
		if picked[f.Name] {
			live = append(live, f.Name)
		}
	}
	fetched := 0
	var syncErrors []error
	for i, label := range live {
		done := 0
		err := a.syncLabel(ss, label, func(n int) {
			done = n
			a.emit(SyncStatus{Running: true, Label: label, Count: fetched + n})
		})
		fetched += done
		if err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("%s: %w", label, err))
			if i+1 < len(live) {
				ss.cl.Close()
				other, dialErr := a.dial()
				if dialErr != nil {
					return errors.Join(append(syncErrors, dialErr)...)
				}
				ss = &session{cl: other}
			}
		}
	}
	if err := a.store.prune(live); err != nil {
		return err
	}
	if err := errors.Join(syncErrors...); err != nil {
		return err
	}
	a.emit(SyncStatus{Count: fetched})

	inbox := a.store.roleFolder("inbox")
	if slices.Contains(live, inbox) {
		if err := a.store.prefetchBodies(ss, inbox, prefetchInbox); err != nil {
			log.Printf("prefetch: %v", err)
		}
	}
	return nil
}

// Prefetch downloads the bodies of messages now on screen, in the background,
// so opening one doesn't wait. A newer call replaces it.
func (a *App) Prefetch(ids []int64, label string) { go a.prefetch(ids, label, a.prefetching.Add(1)) }

func (a *App) prefetch(ids []int64, label string, call int64) {
	left, err := a.store.missingShown(ids, label)
	for len(left) > 0 && err == nil && a.prefetching.Load() == call {
		// About prefetchChunk at a time, so a click never waits long.
		at, size := left[0], 0
		var uids []imap.UID
		for len(left) > 0 && left[0].label == at.label && (size == 0 || size+left[0].size <= prefetchChunk) {
			uids, size = append(uids, imap.UID(left[0].uid)), size+left[0].size
			left = left[1:]
		}
		err = a.imap(func(ss *session) error {
			if err := openUIDs(ss, at.label, at.validity); err != nil {
				return err
			}
			_, _, err := a.store.readBodies(ss, at.label, uids)
			return err
		})
	}
	if err != nil {
		log.Printf("prefetch: %v", err)
	}
}

// pushFlags sends queued read/starred changes. Failures stay queued.
func (a *App) pushFlags() {
	var n int
	if a.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pending_flags)`).Scan(&n); n == 0 {
		return
	}
	if err := a.imap(a.store.pushFlags); err != nil {
		log.Printf("push flags: %v", err)
	}
}

func (a *App) Folders() ([]Folder, error) {
	fs, err := a.store.Folders()
	labels := a.config().Labels
	for i := range fs {
		fs[i].Synced = slices.Contains(labels, fs[i].Name)
	}
	return fs, err
}

func (a *App) Senders(label string) ([]Count, error) { return a.store.Senders(label) }
func (a *App) List(q Query) ([]Msg, error)           { return a.store.List(q) }
func (a *App) Thread(id int64) ([]Msg, error)        { return a.store.Thread(id) }
func (a *App) ThreadMembers(ids []int64, label string) ([]int64, error) {
	return a.store.ThreadMembers(ids, label)
}

// SetFlag sets read (`\Seen`) or starred (`\Flagged`) here, then on the server.
func (a *App) SetFlag(id int64, flag string, value bool) error {
	if err := a.store.setFlag(id, flag, value); err != nil {
		return err
	}
	go a.pushFlags()
	return nil
}

// cachedMessage reads a downloaded message, or returns nil if it isn't. It
// parses while unpacking, so attachments never sit in memory whole.
func (a *App) cachedMessage(id int64) (*Msg, error) {
	packed, err := a.store.packedBody(id)
	if packed == nil || err != nil {
		return nil, err
	}
	raw := flate.NewReader(bytes.NewReader(packed))
	defer raw.Close()
	return parseReader(raw)
}

func (a *App) parsedMessage(id int64) (*Msg, error) {
	if cached, err := a.cachedMessage(id); cached != nil || err != nil {
		return cached, err
	}
	label, uid, validity, err := a.store.bodyLocation(id)
	if err != nil {
		return nil, err
	}
	var b []byte
	var parsed *Msg
	err = a.imap(func(s *session) error {
		var err error
		if parsed, err = a.cachedMessage(id); parsed != nil || err != nil {
			return err
		}
		b, parsed, err = a.store.fetchBody(s, label, uid, validity)
		return err
	})
	if err != nil {
		return nil, err
	}
	if parsed != nil {
		return parsed, nil
	}
	if b == nil {
		return nil, errors.New("the server returned no message; it may have been moved or deleted, try syncing")
	}
	return parseMsg(b)
}

// Open returns a message ready to render and marks it read, here and on the
// server. Remote images load unless Settings blocks them; then only when images
// is true or the sender is on the allow list, and m.Blocked counts the rest.
func (a *App) Open(id int64, images bool) (Msg, error) {
	m, err := a.store.Get(id)
	if err != nil {
		return m, err
	}
	p, err := a.parsedMessage(id)
	if err != nil {
		return m, err
	}
	c := a.config()
	src := proxied
	m.ImagesAllowed = images || !c.BlockImages || slices.Contains(c.ImageSenders, m.FromAddr)
	if !m.ImagesAllowed {
		src = func(string) string { m.Blocked++; return "" }
	}
	m.HTML = rewrite(p.HTML, src, m.ImagesAllowed)
	m.Attachments = p.Attachments
	m.ToAddrs, m.CcAddrs = p.ToAddrs, p.CcAddrs
	m.Unsubscribe, m.OneClick = p.Unsubscribe, p.OneClick
	if m.Labels, err = a.store.labelsOf(id); err != nil {
		return m, err
	}
	if !m.Read {
		m.Read = a.SetFlag(id, `\Seen`, true) == nil
	}
	return m, nil
}

// AllowImages always loads remote images in mail from sender.
func (a *App) AllowImages(sender string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	if !slices.Contains(c.ImageSenders, sender) {
		c.ImageSenders = append(slices.Clone(c.ImageSenders), sender)
	}
	if err := saveStoredConfig(a.dir, &c); err != nil {
		return err
	}
	a.cfg = c
	return nil
}

// Unsubscribe follows message id's List-Unsubscribe header. When the sender
// takes one-click requests it sends one and returns true; otherwise it opens
// the unsubscribe page, or a mail link in the default mail app, and returns false.
func (a *App) Unsubscribe(id int64) (bool, error) {
	p, err := a.parsedMessage(id)
	if err != nil {
		return false, err
	}
	if p.Unsubscribe == "" {
		return false, errors.New("this message has no unsubscribe link")
	}
	if p.OneClick {
		raw, err := a.store.body(id)
		if err != nil {
			return false, err
		}
		if verifiedUnsubscribe(raw, p.Unsubscribe) {
			return true, oneClickUnsubscribe(p.Unsubscribe)
		}
	}
	return false, a.OpenLink(p.Unsubscribe)
}

// Snooze archives Inbox messages and returns them to the Inbox at until (Unix
// seconds). Lightmail has to be running then; one that was closed wakes them at its next start.
func (a *App) Snooze(ids []int64, until int64) ([]Moved, error) {
	if until <= time.Now().Unix() {
		return nil, errors.New("pick a time in the future")
	}
	if len(ids) == 0 {
		return nil, nil
	}
	inbox := a.store.roleFolder("inbox")
	if inbox == "" {
		return nil, errors.New("this account has no Inbox folder")
	}
	if _, err := a.store.locate(ids, inbox); err != nil {
		return nil, err
	}
	mids, err := a.messageIDs(ids)
	if err != nil {
		return nil, err
	}
	for _, mid := range mids {
		if strings.HasPrefix(mid, "nomsgid-") {
			return nil, errors.New("a message without a Message-ID header can't be snoozed")
		}
	}
	// Recorded first: an archived message with no snooze would never come back.
	if err := a.editSnoozed(func(s map[string]int64) {
		for _, mid := range mids {
			s[mid] = until
		}
	}); err != nil {
		return nil, err
	}
	moved, err := a.archive(ids, "")
	var refused *imap.Error
	var offline *net.OpError
	if errors.As(err, &refused) || (errors.As(err, &offline) && offline.Op == "dial") {
		// These surely stayed in the Inbox; after a dropped connection it's unknown.
		if err := a.editSnoozed(func(s map[string]int64) {
			for i, id := range ids {
				if s[mids[i]] == until && !slices.ContainsFunc(moved, func(m Moved) bool { return m.ID == id }) {
					delete(s, mids[i])
				}
			}
		}); err != nil {
			return nil, err
		}
	}
	byID := make(map[int64]string, len(ids))
	for i, id := range ids {
		byID[id] = mids[i]
	}
	for i := range moved {
		moved[i].SnoozeKey = byID[moved[i].ID]
		moved[i].SnoozedUntil = until
	}
	return moveResult(moved, err)
}

// Unsnooze forgets ids' snoozes, for Undo. It leaves the messages where they are.
func (a *App) Unsnooze(ids []int64) error {
	mids, err := a.messageIDs(ids)
	if err != nil {
		return err
	}
	return a.editSnoozed(func(s map[string]int64) {
		for _, mid := range mids {
			delete(s, mid)
		}
	})
}

func (a *App) messageIDs(ids []int64) ([]string, error) {
	keys, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := a.store.db.Query(`SELECT m.message_id FROM json_each(?) input
		JOIN messages m ON m.id=input.value ORDER BY input.key`, string(keys))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0, len(ids))
	for rows.Next() {
		var mid string
		if err := rows.Scan(&mid); err != nil {
			return nil, err
		}
		out = append(out, mid)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) != len(ids) {
		return nil, errors.New("some messages are no longer cached; sync and try again")
	}
	return out, nil
}

func (a *App) editSnoozed(f func(map[string]int64)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	c.Snoozed = maps.Clone(c.Snoozed)
	if c.Snoozed == nil {
		c.Snoozed = map[string]int64{}
	}
	f(c.Snoozed)
	if a.dir != "" { // tests without a data folder
		if err := saveStoredConfig(a.dir, &c); err != nil {
			return err
		}
	}
	a.cfg = c
	return nil
}

func (a *App) wakeSnoozed() {
	for {
		if err := a.wake(time.Now().Unix()); err != nil {
			log.Printf("snooze: %v", err)
		}
		time.Sleep(time.Minute)
	}
}

// wake puts messages whose snooze is over back in the Inbox: in Gmail, a copy
// from All Mail adds the Inbox label. One no longer in All Mail was deleted
// meanwhile, so its snooze is simply dropped.
func (a *App) wake(now int64) error {
	due := make(map[string]int64)
	for mid, t := range a.config().Snoozed {
		if t <= now {
			due[mid] = t
		}
	}
	if len(due) == 0 {
		return nil
	}
	all, inbox := a.store.roleFolder("all"), a.store.roleFolder("inbox")
	if all == "" || inbox == "" {
		return errors.New("waiting for the first sync to find All Mail and the Inbox")
	}
	var woke []string
	err := a.imapWrite(func(ss *session) error {
		if err := ss.open(all); err != nil {
			return err
		}
		keys := slices.Collect(maps.Keys(due))
		for chunk := range slices.Chunk(keys, 24) {
			current := a.config().Snoozed
			mids := make([]string, 0, len(chunk))
			var criteria imap.SearchCriteria
			for _, mid := range chunk {
				if current[mid] != due[mid] {
					continue
				}
				next := imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + mid + ">"}}}
				if len(mids) == 0 {
					criteria = next
				} else {
					criteria = imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{criteria, next}}}
				}
				mids = append(mids, mid)
			}
			if len(mids) == 0 {
				continue
			}
			d, err := ss.cl.UIDSearch(&criteria, nil).Wait()
			if err != nil {
				return err
			}
			if uids := d.AllUIDs(); len(uids) > 0 {
				if _, err := ss.cl.Copy(imap.UIDSetNum(uids...), inbox).Wait(); err != nil {
					return err
				}
			}
			woke = append(woke, mids...)
		}
		return nil
	})
	if len(woke) > 0 {
		if err := a.editSnoozed(func(s map[string]int64) {
			for _, mid := range woke {
				if s[mid] == due[mid] {
					delete(s, mid)
				}
			}
		}); err != nil {
			return err
		}
		go a.syncInbox()
	}
	return err
}

func externalURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Hostname() == "" {
			return "", errors.New("link has no host")
		}
	case "mailto":
		if u.Opaque == "" {
			return "", errors.New("mail link has no address")
		}
	default:
		return "", errors.New("only web and mail links can be opened")
	}
	return u.String(), nil
}

// ShellExecute passes the URL directly to its handler without a command shell.
func (a *App) OpenLink(raw string) error {
	u, err := externalURL(raw)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(u)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, p, nil, nil, windows.SW_SHOWNORMAL)
}

func (a *App) withAttachment(id int64, i int, use func(Attachment, io.Reader) error) error {
	if i < 0 {
		return errors.New("no such attachment")
	}
	packed, err := a.store.packedBody(id)
	if err != nil {
		return err
	}
	if packed == nil {
		if _, err := a.parsedMessage(id); err != nil {
			return err
		}
		packed, err = a.store.packedBody(id)
		if err != nil {
			return err
		}
		if packed == nil {
			return errors.New("message is no longer cached")
		}
	}
	raw := flate.NewReader(bytes.NewReader(packed))
	defer raw.Close()
	at, body, err := selectAttachment(raw, i)
	if err != nil {
		return err
	}
	return use(at, body)
}

func writeAttachment(path string, body io.Reader) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".lightmail-attachment-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := io.Copy(f, body)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// SaveAttachment asks where to save attachment i of message id and writes it
// there. It returns the path, or "" if the user cancelled.
func (a *App) SaveAttachment(id int64, i int) (string, error) {
	var path string
	err := a.withAttachment(id, i, func(at Attachment, body io.Reader) error {
		var err error
		path, err = runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{
			Title: "Save attachment", DefaultDirectory: a.dialogDir(), DefaultFilename: safeName(at.Name),
		})
		if err != nil || path == "" {
			return err
		}
		if err := writeAttachment(path, body); err != nil {
			return err
		}
		markDownloaded(path) // best effort: a USB stick's FAT32 can't hold the mark
		return nil
	})
	return path, err
}

// markDownloaded adds the Mark of the Web, as a browser does.
func markDownloaded(path string) error {
	return os.WriteFile(path+":Zone.Identifier", []byte("[ZoneTransfer]\r\nZoneId=3\r\n"), 0o600)
}

// viewable lists the attachment types that may open in their default app:
// documents, images and media. Programs, scripts, shortcuts, HTML and
// archives can carry code that runs on open, so those can only be saved.
var viewable = map[string]bool{
	".pdf": true, ".txt": true, ".csv": true, ".ics": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true, ".heic": true,
	".docx": true, ".xlsx": true, ".pptx": true, ".odt": true, ".ods": true, ".odp": true,
	".mp3": true, ".m4a": true, ".wav": true, ".mp4": true, ".mov": true,
}

// canOpen goes by the name the file would be written under, so tricks like a
// trailing dot or a stream name can't turn a program into a "document".
func canOpen(name string) bool { return viewable[strings.ToLower(filepath.Ext(safeName(name)))] }

// openDir holds attachments opened in place; emptied at startup, since the
// apps viewing them keep the files locked while open.
func openDir() string { return filepath.Join(os.TempDir(), "lightmail-open") }

// OpenAttachment writes attachment i to a temporary folder and opens it in its
// default app. The file is marked as downloaded from the internet (Mark of the
// Web), so Office opens it in Protected View and SmartScreen still applies.
func (a *App) OpenAttachment(id int64, i int) error {
	return a.withAttachment(id, i, func(at Attachment, body io.Reader) error {
		if !at.Open {
			return fmt.Errorf("%s could run code when opened, so save it instead", at.Name)
		}
		if err := os.MkdirAll(openDir(), 0o700); err != nil {
			return err
		}
		dir, err := os.MkdirTemp(openDir(), "")
		if err != nil {
			return err
		}
		path := filepath.Join(dir, safeName(at.Name))
		opened := false
		defer func() {
			if !opened {
				os.Remove(path)
				os.Remove(dir)
			}
		}()
		if err := writeAttachment(path, body); err != nil {
			return err
		}
		if err := markDownloaded(path); err != nil {
			return fmt.Errorf("couldn't mark the file as downloaded, so it wasn't opened: %w", err)
		}
		p, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return err
		}
		if err := windows.ShellExecute(0, nil, p, nil, nil, windows.SW_SHOWNORMAL); err != nil {
			return err
		}
		opened = true
		return nil
	})
}

func (a *App) SaveEmail(id int64, images bool) (string, error) {
	m, err := a.store.Get(id)
	if err != nil {
		return "", err
	}
	p, err := a.parsedMessage(id)
	if err != nil {
		return "", err
	}
	m.HTML = p.HTML
	c := a.config()
	return saveEmail(a.dir, a.saveDir(), m, images || !c.BlockImages || slices.Contains(c.ImageSenders, m.FromAddr))
}
