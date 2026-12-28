package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// Moved records one message that changed folders, enough to undo it.
// From is "" when a label was added (a copy) rather than moved.
type Moved struct {
	ID           int64  `json:"id"`
	From         string `json:"from"`
	To           string `json:"to"`
	UID          uint32 `json:"uid"` // in To; 0 if the server didn't say (no UIDPLUS), which rules out undo
	Validity     uint32 `json:"validity"`
	Error        string `json:"error,omitempty"`
	SnoozeKey    string `json:"snoozeKey,omitempty"`
	SnoozedUntil int64  `json:"snoozedUntil,omitempty"`
}

type loc struct {
	id       int64
	uid      uint32
	validity uint32
}

// locate groups ids by the folder they'll leave: from, or wherever each one
// lives when from is "" (the All mail view).
func (s *Store) locate(ids []int64, from string) (map[string][]loc, error) {
	out := map[string][]loc{}
	for _, id := range ids {
		var l loc
		label := from
		var err error
		if from == "" {
			err = s.db.QueryRow(`SELECT l.label,l.uid,state.uidvalidity FROM message_labels l
				JOIN label_state state ON state.label=l.label WHERE l.message_id=? ORDER BY l.label LIMIT 1`, id).Scan(&label, &l.uid, &l.validity)
		} else {
			err = s.db.QueryRow(`SELECT l.uid,state.uidvalidity FROM message_labels l JOIN label_state state
				ON state.label=l.label WHERE l.message_id=? AND l.label=?`, id, from).Scan(&l.uid, &l.validity)
		}
		if err != nil {
			return nil, fmt.Errorf("message %d is not in %s any more; sync and try again", id, from)
		}
		l.id = id
		out[label] = append(out[label], l)
	}
	return out, nil
}

// transfer moves (or copies) uids from the folder to another and returns the
// UIDs they got there, keyed by old UID, when the server reports them.
func (s *Store) openCached(ss *session, label string) error {
	validity, _ := s.labelState(label)
	return openUIDs(ss, label, validity)
}

func openUIDs(ss *session, label string, validity uint32) error {
	if err := ss.open(label); err != nil {
		return err
	}
	if validity == 0 || ss.validity != validity {
		return fmt.Errorf("message identifiers changed in %q; sync and try again", label)
	}
	return nil
}

func transfer(ss *session, from string, uids []imap.UID, to string, copy bool) (map[imap.UID]imap.UID, uint32, error) {
	if err := ss.open(from); err != nil {
		return nil, 0, err
	}
	set := imap.UIDSetNum(uids...)
	var src, dst imap.NumSet
	var validity uint32
	if copy {
		d, err := ss.cl.Copy(set, to).Wait()
		if err != nil {
			return nil, 0, err
		}
		src, dst, validity = d.SourceUIDs, d.DestUIDs, d.UIDValidity
	} else {
		d, err := ss.cl.Move(set, to).Wait()
		if err != nil {
			return nil, 0, err
		}
		src, dst, validity = d.SourceUIDs, d.DestUIDs, d.UIDValidity
	}
	out := map[imap.UID]imap.UID{}
	s, _ := src.(imap.UIDSet)
	d, _ := dst.(imap.UIDSet)
	if ss, ok := s.Nums(); ok {
		if dd, ok := d.Nums(); ok && len(ss) == len(dd) {
			for i := range ss {
				out[ss[i]] = dd[i]
			}
		}
	}
	return out, validity, nil
}

// expunge removes uids from a folder. In Gmail that drops the folder's label;
// in Trash or Spam it deletes the message for good.
func expunge(ss *session, folder string, uids []imap.UID) error {
	if err := ss.open(folder); err != nil {
		return err
	}
	caps := ss.cl.Caps()
	if !caps.Has(imap.CapUIDPlus) && !caps.Has(imap.CapIMAP4rev2) {
		return errors.New("this server does not support safe deletion by UID")
	}
	set := imap.UIDSetNum(uids...)
	del := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := ss.cl.Store(set, del, nil).Close(); err != nil {
		return err
	}
	return ss.cl.UIDExpunge(set).Close()
}

// labelled returns the ids that are in label.
func (s *Store) labelled(ids []int64, label string) (map[int64]bool, error) {
	j, _ := json.Marshal(ids)
	rows, err := s.db.Query(`SELECT message_id FROM message_labels WHERE label=? AND message_id IN (SELECT value FROM json_each(?))`, label, string(j))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// relabel applies one finished server change to the cache: id left from (if
// any) and, when to is synced and its UID known, arrived there.
func (s *Store) relabel(moves []Moved, synced []string) error {
	ids := make([]int64, len(moves))
	for i, m := range moves {
		ids[i] = m.ID
	}
	s.touch(ids...)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range moves {
		if m.From != "" {
			if _, err := tx.Exec(`DELETE FROM message_labels WHERE message_id=? AND label=?`, m.ID, m.From); err != nil {
				return err
			}
		}
		if m.To != "" && m.UID != 0 && m.Validity != 0 && slices.Contains(synced, m.To) {
			if _, err := tx.Exec(`INSERT INTO label_state(label,uidvalidity,last_uid) VALUES(?,?,0) ON CONFLICT(label) DO NOTHING`, m.To, m.Validity); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO message_labels SELECT ?1,?2,?3
				WHERE EXISTS(SELECT 1 FROM messages WHERE id=?1)
				AND EXISTS(SELECT 1 FROM label_state WHERE label=?2 AND uidvalidity=?4)
				ON CONFLICT(message_id,label) DO UPDATE SET uid=excluded.uid`, m.ID, m.To, m.UID, m.Validity); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// move is the one primitive behind archive, delete, spam, drag-and-drop and
// add-label: UID MOVE (or COPY) on the server, then the cache. A message left
// in no synced folder drops out of every view and is pruned on the next
// sync, which keeps its row around for Undo until then.
func (a *App) move(ids []int64, from, to string, copy bool) ([]Moved, error) {
	if to == "" {
		return nil, errors.New("no destination folder")
	}
	groups, err := a.store.locate(ids, from)
	if err != nil {
		return nil, err
	}
	synced := a.config().Labels
	all, trash, junk := a.store.roleFolder("all"), a.store.roleFolder("trash"), a.store.roleFolder("junk")
	var out []Moved
	err = a.imapWrite(func(ss *session) error {
		for src, locs := range groups {
			if src == to {
				continue
			}
			// Out of All Mail, Gmail treats a move as delete. Filing elsewhere
			// means adding a label, so copy; Trash and Spam really are moves.
			cp := copy || (src != "" && src == all && to != trash && to != junk)
			if err := openUIDs(ss, src, locs[0].validity); err != nil {
				return err
			}
			uids := make([]imap.UID, len(locs))
			for i, l := range locs {
				if l.validity != locs[0].validity {
					return errors.New("mailbox changed during the action; sync and try again")
				}
				uids[i] = imap.UID(l.uid)
			}
			dest, validity, err := transfer(ss, src, uids, to, cp)
			if err != nil {
				return err
			}
			start := len(out)
			missing := false
			for _, l := range locs {
				uid := uint32(dest[imap.UID(l.uid)])
				if validity != 0 && uid == 0 {
					missing = true
					continue
				}
				m := Moved{ID: l.id, From: src, To: to, UID: uid, Validity: validity}
				if cp {
					m.From = ""
				}
				out = append(out, m)
			}
			if err := a.store.relabel(out[start:], synced); err != nil {
				return err
			}
			if missing {
				return errors.New("some messages had already moved; sync and try again")
			}
		}
		return nil
	})
	if err != nil {
		go a.Sync()
	}
	return out, err
}

// Move takes messages out of from (the folder being viewed, or "" for each
// message's own folder) and puts them in to.
func moveResult(moves []Moved, err error) ([]Moved, error) {
	if err != nil && len(moves) > 0 {
		return append(moves, Moved{Error: err.Error()}), nil
	}
	return moves, err
}

func (a *App) Move(ids []int64, from, to string) ([]Moved, error) {
	return moveResult(a.move(ids, from, to, false))
}

// AddLabel files messages under to as well, leaving them where they are.
// Those already there are left out, so Undo won't take a label they had before.
func (a *App) AddLabel(ids []int64, to string) ([]Moved, error) {
	have, err := a.store.labelled(ids, to)
	if err != nil {
		return nil, err
	}
	return moveResult(a.move(slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return have[id] }), "", to, true))
}

// Archive takes messages out of from (normally the Inbox). In Gmail that is a
// move to All Mail, which keeps the message and drops the label.
func (a *App) Archive(ids []int64, from string) ([]Moved, error) {
	return moveResult(a.archive(ids, from))
}

func (a *App) archive(ids []int64, from string) ([]Moved, error) {
	if from == "" {
		from = a.store.roleFolder("inbox")
		in, err := a.store.labelled(ids, from)
		if err != nil {
			return nil, err
		}
		if len(in) > 0 { // search results mix in mail that is archived already
			ids = slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return !in[id] })
		}
	}
	to := a.store.roleFolder("all")
	if to == "" {
		to = a.store.roleFolder("archive")
	}
	if to == "" {
		return nil, errors.New("this account has no All Mail or Archive folder")
	}
	return a.move(ids, from, to, false)
}

// Trash moves messages to Trash; Gmail empties it after 30 days.
func (a *App) Trash(ids []int64, from string) ([]Moved, error) {
	to := a.store.roleFolder("trash")
	if to == "" {
		return nil, errors.New("this account has no Trash folder")
	}
	return moveResult(a.move(ids, from, to, false))
}

// Spam moves messages to Spam.
func (a *App) Spam(ids []int64, from string) ([]Moved, error) {
	to := a.store.roleFolder("junk")
	if to == "" {
		return nil, errors.New("this account has no Spam folder")
	}
	return moveResult(a.move(ids, from, to, false))
}

// DeleteForever expunges messages from folder (meant for Trash and Spam). No undo.
func (a *App) DeleteForever(ids []int64, folder string) error {
	if role := a.store.folderRole(folder); role != "trash" && role != "junk" {
		return errors.New("permanent deletion requires the Trash or Spam folder")
	}
	if len(ids) == 0 {
		return nil
	}
	groups, err := a.store.locate(ids, folder)
	if err != nil {
		return err
	}
	return a.imapWrite(func(ss *session) error {
		locs := groups[folder]
		if err := openUIDs(ss, folder, locs[0].validity); err != nil {
			return err
		}
		uids := make([]imap.UID, len(locs))
		for i, l := range locs {
			uids[i] = imap.UID(l.uid)
		}
		if err := expunge(ss, folder, uids); err != nil {
			return err
		}
		moves := make([]Moved, 0, len(locs))
		for _, l := range locs {
			moves = append(moves, Moved{ID: l.id, From: folder})
		}
		return a.store.relabel(moves, nil)
	})
}

// Undo reverses moves and added labels. Moving back out of All Mail would
// delete the message in Gmail, so that direction copies instead (re-adds the label).
func (a *App) Undo(moves []Moved) error {
	all := a.store.roleFolder("all")
	synced := a.config().Labels
	type group struct {
		from, to string
		validity uint32
	}
	groups := make(map[group][]Moved)
	for _, m := range moves {
		if m.UID == 0 || m.Validity == 0 {
			return errors.New("the server didn't report where the message went, so it can't be undone")
		}
		g := group{m.From, m.To, m.Validity}
		groups[g] = append(groups[g], m)
	}
	return a.imapWrite(func(ss *session) error {
		for g, batch := range groups {
			if err := openUIDs(ss, g.to, g.validity); err != nil {
				return err
			}
			uids := make([]imap.UID, len(batch))
			for i, m := range batch {
				// Undone and redone since, it has a newer UID than the first move recorded.
				a.store.db.QueryRow(`SELECT l.uid FROM message_labels l JOIN label_state st ON st.label=l.label
					WHERE l.message_id=? AND l.label=? AND st.uidvalidity=?`, m.ID, m.To, m.Validity).Scan(&m.UID)
				uids[i] = imap.UID(m.UID)
			}
			changed := make([]Moved, 0, len(batch))
			var dest map[imap.UID]imap.UID
			var validity uint32
			copy := g.to == all && g.from != ""
			if g.from == "" {
				if err := expunge(ss, g.to, uids); err != nil {
					return err
				}
			} else {
				var err error
				dest, validity, err = transfer(ss, g.to, uids, g.from, copy)
				if err != nil {
					return err
				}
			}
			var restored []Moved
			for i, m := range batch {
				uid := uint32(dest[uids[i]])
				if g.from != "" && uid == 0 {
					continue
				}
				back := Moved{ID: m.ID, From: g.to, To: g.from, UID: uid, Validity: validity}
				if copy {
					back.From = ""
				}
				changed = append(changed, back)
				if m.SnoozeKey != "" {
					restored = append(restored, m)
				}
			}
			if len(restored) != 0 {
				if err := a.editSnoozed(func(entries map[string]int64) {
					for _, m := range restored {
						if entries[m.SnoozeKey] == m.SnoozedUntil {
							delete(entries, m.SnoozeKey)
						}
					}
				}); err != nil {
					return err
				}
			}
			if err := a.store.relabel(changed, synced); err != nil {
				return err
			}
			if len(changed) != len(batch) {
				return errors.New("some messages had already moved; sync and try again")
			}
		}
		return nil
	})
}

// SetFlags sets read (`\Seen`) or starred (`\Flagged`) on several messages.
func (a *App) SetFlags(ids []int64, flag string, value bool) error {
	if err := a.store.setFlags(ids, flag, value); err != nil {
		return err
	}
	go a.pushFlags()
	return nil
}

// userLabel refuses system folders (Inbox, Trash...) for create/rename/delete.
func (a *App) userLabel(name string) error {
	if name == "" {
		return errors.New("label name is empty")
	}
	if a.store.roleFolder("inbox") == name || a.store.folderRole(name) != "" {
		return fmt.Errorf("%s is a system folder", name)
	}
	return nil
}

// CreateLabel makes a label on the server and syncs it from now on.
func (a *App) CreateLabel(name string) error {
	if err := a.userLabel(name); err != nil {
		return err
	}
	if err := a.imapWrite(func(ss *session) error { return ss.cl.Create(name, nil).Wait() }); err != nil {
		return err
	}
	if _, err := a.store.db.Exec(`INSERT OR IGNORE INTO folders VALUES(?, '')`, name); err != nil {
		return err
	}
	return a.editLabels(func(ls []string) []string { return append(ls, name) })
}

// RenameLabel renames a label and, as Gmail does, the labels nested under it.
func (a *App) RenameLabel(old, name string) error {
	if err := a.userLabel(old); err != nil {
		return err
	}
	if err := a.userLabel(name); err != nil {
		return err
	}
	err := a.imapWrite(func(ss *session) error {
		if ss.sel == old || strings.HasPrefix(ss.sel, old+"/") {
			ss.sel = "" // renaming the selected folder leaves the session unsure where it is
		}
		if err := ss.cl.Rename(old, name, nil).Wait(); err != nil {
			return err
		}
		// Gmail renames nested labels too; a server that doesn't leaves them behind.
		left, err := ss.cl.List("", old+"/*", nil).Collect()
		if err != nil {
			return err
		}
		for _, l := range left {
			if err := ss.cl.Rename(l.Mailbox, name+strings.TrimPrefix(l.Mailbox, old), nil).Wait(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := a.store.renameLabel(old, name); err != nil {
		return err
	}
	return a.editLabels(func(ls []string) []string {
		for i, l := range ls {
			if l == old || strings.HasPrefix(l, old+"/") {
				ls[i] = name + strings.TrimPrefix(l, old)
			}
		}
		return ls
	})
}

// DeleteLabel deletes a label. In Gmail the messages stay, in All Mail and their other labels.
func (a *App) DeleteLabel(name string) error {
	if err := a.userLabel(name); err != nil {
		return err
	}
	err := a.imapWrite(func(ss *session) error {
		if ss.sel == name {
			if err := ss.cl.Unselect().Wait(); err != nil {
				return err
			}
			ss.sel = ""
		}
		return ss.cl.Delete(name).Wait()
	})
	if err != nil {
		return err
	}
	if _, err := a.store.db.Exec(`DELETE FROM folders WHERE name=?`, name); err != nil {
		return err
	}
	if err := a.editLabels(func(ls []string) []string { return slices.DeleteFunc(ls, func(l string) bool { return l == name }) }); err != nil {
		return err
	}
	return a.store.prune(a.config().Labels)
}

// editLabels changes the synced folder list and saves it.
func (a *App) editLabels(f func([]string) []string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.cfg
	c.Labels = f(slices.Clone(c.Labels))
	if a.dir != "" {
		if err := saveStoredConfig(a.dir, &c); err != nil {
			return err
		}
	}
	a.cfg = c
	return nil
}
