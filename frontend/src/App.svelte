<script>
  import { onMount, tick, untrack } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'
  import {
    GetConfig, GetSyncStatus, Folders, Senders, List, Open, AllowImages, SetFlags, SaveEmail, SaveAttachment, OpenAttachment, Sync, SetAppearance, SetReaderZoom,
    Archive, Trash, Spam, Move, AddLabel, DeleteForever, Undo, CreateLabel, RenameLabel, DeleteLabel,
    Thread, ThreadMembers, Snooze, Unsubscribe, Prefetch, SyncFolder,
  } from '../wailsjs/go/main/App'
  import { EventsOn, WindowSetTitle } from '../wailsjs/runtime/runtime'
  import Reader from './Reader.svelte'
  import MailList from './MailList.svelte'
  import Picker from './Picker.svelte'
  import Settings, { zooms } from './Settings.svelte'
  import { resize } from './resize.js'
  import { selectMessage } from './selection.js'

  let view = $state('reader') // reader | settings
  let q = $state({ label: '', sender: '', search: '', sort: stored('sort', 'date:desc'), threads: stored('threads', false) })
  let items = $state([])
  let more = $state(true)
  let ready = $state(true) // an account is set up; false on first run
  let folders = $state([]) // every server folder, with local counts
  let senders = $state([])
  let senderFilter = $state('')
  let msg = $state(null) // the open message
  let memberOpen = $state(false)
  let thread = $state([]) // the open message's conversation, oldest first
  let snoozing = $state(false) // the Snooze dialog is open
  let snoozeAt = $state('') // its date and time field
  const selected = new SvelteSet() // ids picked with Ctrl/Shift+click, the checkbox or x
  let anchor = null // last picked row, for Shift+click ranges
  let picker = $state(null) // 'move' | 'label' while the folder picker is open
  let dropOn = $state('') // folder under a drag
  let menu = $state(null) // { x, y, path, folder } while a label's right-click menu is open
  let sync = $state({ running: false, count: 0, error: '' })
  let syncError = '' // the last finished sync's error, toasted once
  let syncedAt = $state(null)
  let toast = $state(null)
  let trouble = $state(null) // the last error; stays until dismissed, whatever toasts come and go
  let question = $state(null) // { text, ok, value, resolve } while ask() waits for an answer
  let helpEl = $state()
  let searchEl = $state()
  let listEl = $state()
  let mainEl = $state()
  let chipEl = $state()
  let settingsDirty = $state(false)

  // System folders by role, in Gmail's order. User labels sit between them and Spam/Trash.
  const roleNames = { inbox: 'Inbox', flagged: 'Starred', important: 'Important', sent: 'Sent', drafts: 'Drafts', all: 'All Mail', archive: 'Archive', junk: 'Spam', trash: 'Trash' }
  const roleOrder = Object.keys(roleNames)
  const nameOf = (f) => roleNames[f.role] ?? f.name
  let byName = $derived(Object.fromEntries(folders.map((f) => [f.name, f])))
  const label = (name) => (byName[name] ? nameOf(byName[name]) : name)
  const roleFolder = (role) => folders.find((f) => f.role === role)?.name ?? ''
  const noCount = new Set(['sent', 'drafts', 'all', 'archive', 'junk', 'trash'])

  // Searching spans all mail, like Gmail; actions then work on each message where it lives.
  let from = $derived(q.search ? '' : q.label)
  function memberSource(labels, source) {
    if (labels.includes(source)) return source
    return labels.find((name) => byName[name]?.role === 'inbox')
      ?? labels.find((name) => !['all', 'trash', 'junk'].includes(byName[name]?.role))
      ?? labels[0] ?? ''
  }
  let actionFolder = $derived(!selected.size && memberOpen ? memberSource(msg?.labels ?? [], from) : from)
  let role = $derived(byName[actionFolder]?.role ?? '')

  let synced = $derived(folders.filter((f) => f.synced))
  let system = $derived(synced.filter((f) => f.role && f.role !== 'junk' && f.role !== 'trash').sort((a, b) => roleOrder.indexOf(a.role) - roleOrder.indexOf(b.role)))
  let bin = $derived(synced.filter((f) => f.role === 'junk' || f.role === 'trash').sort((a, b) => roleOrder.indexOf(a.role) - roleOrder.indexOf(b.role)))

  // User labels as a tree: "Work/Clients/Acme" nests under Work. Parents that
  // aren't folders themselves still show, so the branch can fold.
  let collapsed = new SvelteSet(stored('collapsed', []))
  function stored(key, fallback) {
    try {
      return JSON.parse(localStorage.getItem(key)) ?? fallback
    } catch {
      return fallback
    }
  }
  function fold(path) {
    collapsed.has(path) ? collapsed.delete(path) : collapsed.add(path)
    try {
      localStorage.setItem('collapsed', JSON.stringify([...collapsed]))
    } catch {}
  }
  const cmpPath = (a, b) => {
    const x = a.split('/'), y = b.split('/')
    for (let i = 0; i < Math.min(x.length, y.length); i++) {
      const c = x[i].localeCompare(y[i])
      if (c) return c
    }
    return x.length - y.length
  }
  let allTree = $derived.by(() => {
    const rows = []
    const seen = new Set()
    for (const f of synced.filter((f) => !f.role).sort((a, b) => cmpPath(a.name, b.name))) {
      const parts = f.name.split('/')
      for (let i = 1; i <= parts.length; i++) {
        const path = parts.slice(0, i).join('/')
        if (seen.has(path)) continue
        seen.add(path)
        rows.push({ path, text: parts[i - 1], depth: i - 1, folder: byName[path]?.synced ? byName[path] : null })
      }
    }
    for (let i = 0; i < rows.length; i++) rows[i].kids = !!rows[i + 1]?.path.startsWith(rows[i].path + '/')
    return rows
  })
  let tree = $derived(allTree.filter((r) => {
    const parts = r.path.split('/')
    return !parts.slice(0, -1).some((_, i) => collapsed.has(parts.slice(0, i + 1).join('/')))
  }))

  let visibleSenders = $derived(
    // Empty filter: only the sender being viewed, so it can still be cleared.
    senderFilter ? senders.filter((s) => (s.name + s.key).toLowerCase().includes(senderFilter.toLowerCase())) : senders.filter((s) => s.key === q.sender),
  )

  // Rows taken out by an action stay out of reloads that may have read the cache
  // before the action finished: id -> null while it runs, then the number of the
  // last load started by then. A load started later reads the result itself.
  const hidden = new Map()
  let loads = 0
  let generation = 0
  let pageBusy = $state(true)
  let focusFirst = false // Enter in the search box goes to the results once they load
  // Where you were in each folder: the open message, scroll offset and rows loaded.
  const places = new Map()
  let place = null
  let scope = ''
  let offset = 0
  let cursor = null
  const same = (a, b) => a && Object.keys({ ...a, ...b }).every((k) => String(a[k]) === String(b[k]))
  const queryKey = () => JSON.stringify($state.snapshot(q))
  async function load(reset, keepScroll) {
    const gen = generation
    if (!reset && pageBusy) return
    pageBusy = true
    const n = ++loads
    const key = queryKey()
    const query = { ...$state.snapshot(q), label: from }
    const wanted = Math.max(100, reset && keepScroll ? items.length : 0, reset ? place?.count ?? 0 : 0)
    const start = reset ? 0 : offset
    let last = reset ? null : cursor
    let page = []
    try {
      for (let pos = start; pos < start + wanted;) {
        const limit = Math.min(5000, start + wanted - pos)
        const part = (await List({ ...query, after: last ?? undefined, offset: pos, limit })) ?? []
        if (gen !== generation || key !== queryKey() || n !== loads) return
        page.push(...part)
        pos += part.length
        if (part.length) last = part.at(-1)
        if (part.length < limit) break
      }
      if (gen !== generation || key !== queryKey() || n !== loads) return
      offset = start + page.length
      cursor = last
      more = page.length === wanted
      page = page.filter((m) => !hidden.has(m.id) || (hidden.get(m.id) !== null && n > hidden.get(m.id)))
      for (const [id, last] of hidden) if (last !== null && n > last) hidden.delete(id)
      const seen = new Set(reset ? [] : items.map((m) => m.id))
      page = page.filter((m) => !seen.has(m.id) && seen.add(m.id))
      if (reset && keepScroll) { // a sync mostly brings the same rows; keep those, so only changed ones redraw
        const old = new Map(items.map((m) => [m.id, m]))
        page = page.map((m) => (same(old.get(m.id), m) ? old.get(m.id) : m))
      }
      items = reset ? page : [...items, ...page]
      if (reset) place ? goBack() : !keepScroll && reveal('center')
      prefetch()
      if (focusFirst && items.length) focusRow(items[0].id)
      focusFirst = false
    } catch (e) {
      if (gen === generation && n === loads) fail("Couldn't load messages. " + e)
    } finally {
      if (gen === generation && n === loads) pageBusy = false
    }
  }
  // Download what's on screen and a little below, so opening it doesn't wait.
  function prefetch() {
    clearTimeout(prefetch.t)
    prefetch.t = setTimeout(() => {
      if (!listEl || !items.length) return
      const r = listEl.getBoundingClientRect()
      const id = +document.elementFromPoint(r.left + r.width / 2, r.top + 10)?.closest('.item')?.dataset.id
      const i = Math.max(0, items.findIndex((m) => m.id === id))
      Prefetch(items.slice(i, i + 40).map((m) => m.id), q.label)
    }, 150)
  }
  // Return to a folder's saved place. A message left unread stays closed, since opening marks it read.
  async function goBack() {
    const { id, top } = place
    place = null
    const m = items.find((m) => m.id === id)
    if (m?.read && !msg) open(m)
    await tick()
    if (listEl) listEl.scrollTop = top
  }
  async function focusRow(id) {
    await tick()
    const row = listEl?.querySelector(`[data-id="${id}"]`)
    row?.focus({ preventScroll: true })
    row?.scrollIntoView({ block: 'nearest' })
  }
  function toResults() {
    focusFirst = pageBusy
    if (!pageBusy && items.length) focusRow(items[0].id)
  }
  // Scroll the open message's row into view (in conversations, its conversation's
  // row), or to the top when it isn't listed.
  async function reveal(block = 'nearest') {
    await tick()
    if (!listEl) return
    const id = items.some((m) => m.id === msg?.id) ? msg.id : items.find((m) => thread.some((t) => t.id === m.id))?.id
    const row = id && listEl.querySelector(`[data-id="${id}"]`)
    row ? row.scrollIntoView({ block }) : (listEl.scrollTop = 0)
  }
  // A new layout or density moves rows, and coming back from Settings rebuilds the list.
  $effect(() => {
    look.layout, look.density, view
    untrack(() => view === 'reader' && reveal('center'))
  })

  let chosen = false
  let countRequest = 0
  let senderRequest = 0
  const senderPending = new Map()
  async function loadSenders(folder) {
    const n = ++senderRequest
    let pending = senderPending.get(folder)
    if (!pending) {
      pending = Senders(folder).finally(() => senderPending.delete(folder))
      senderPending.set(folder, pending)
    }
    try {
      const result = (await pending) ?? []
      if (n === senderRequest && folder === from) senders = result
    } catch (e) {
      if (n === senderRequest) fail("Couldn't load senders. " + e)
    }
  }
  async function counts() {
    const n = ++countRequest
    const result = (await Folders()) ?? []
    if (n !== countRequest) return
    folders = result
    const unread = folders.find((f) => f.role === 'inbox')?.unread
    WindowSetTitle(unread ? `(${unread}) Lightmail` : 'Lightmail') // shows on the taskbar
    if (!chosen && folders.length) {
      chosen = true
      const last = stored('lastFolder', '')
      const folder = synced.find((f) => f.name === last) ?? synced.find((f) => f.role === 'inbox') ?? synced[0]
      if (folder && !q.label) q.label = folder.name
    }
    if (senderFilter || q.sender) loadSenders(from)
  }

  // Reload the list when any filter changes; search is debounced.
  let timer
  $effect(() => {
    const { label, sender, search, sort, threads } = q
    untrack(() => {
      generation++
      const next = JSON.stringify([label, sender, search])
      if (next !== scope) {
        // A new sort or grouping keeps the message open; another folder or search doesn't.
        if (scope && !JSON.parse(scope)[2] && !place) places.set(scope, { id: msg?.id, top: listEl?.scrollTop ?? 0, count: items.length })
        if (label && label !== (scope && JSON.parse(scope)[0])) SyncFolder(label)
        scope = next
        place = places.get(next) ?? null
        openRequest++
        msg = null
        thread = []
        memberOpen = false
      }
      pageBusy = true
      items = []
      offset = 0
      cursor = null
      more = false
      picker = null
      snoozing = false
      selected.clear() // rows the new filter hides mustn't stay picked
      anchor = null
      if (label) try { localStorage.setItem('lastFolder', JSON.stringify(label)) } catch {}
    })
    clearTimeout(timer)
    timer = setTimeout(() => load(true), search ? 200 : 0)
  })
  $effect(() => {
    const folder = from
    const needed = senderFilter || q.sender
    if (needed) loadSenders(folder)
    else { senderRequest++; senders = [] }
  })

  // Leaving Settings with unsaved edits asks first; false means stay.
  async function leave() {
    return view !== 'settings' || !settingsDirty || !!(await ask('Discard your unsaved changes to Settings?', 'Discard'))
  }

  async function back() {
    if (!(await leave())) return
    view = 'reader'
    focusRow(msg?.id ?? items[0]?.id)
  }

  async function go(name) {
    if (!(await leave())) return
    q.label = name
    q.sender = ''
    q.search = ''
    view = 'reader'
    selected.clear()
  }

  // Toasts fade after 6 seconds (10 with Undo) unless hovered; errors stay until dismissed.
  // A plain toast joins an Undo toast instead of replacing it, and a new Undo toast
  // keeps the one it covers, so pressing z again undoes the action before.
  function flash(text, action, fn) {
    toast = !action && toast?.action ? { ...toast, text: `${toast.text} ${text}` } : { text, action, fn, prev: action && toast?.action ? toast : null }
    later()
  }
  function fail(text, action = 'Dismiss', fn = () => {}) {
    trouble = { text, action, fn }
  }
  function syncFailed(error) {
    if (/login|password/i.test(error)) fail('Sync failed: ' + error, 'Open Settings', () => (view = 'settings'))
    else fail('Sync failed: ' + error)
    trouble.sync = true
  }
  function settle() {
    const { fn } = trouble
    trouble = null
    fn()
  }
  function runToast() {
    const { fn, prev } = toast
    toast = prev ?? null
    later()
    fn()
  }
  function later() {
    clearTimeout(flash.t)
    flash.t = setTimeout(() => (toast = null), toast?.action ? 10000 : 6000)
  }

  // In-app stand-in for confirm() and prompt(): resolves to true, the typed text, or null.
  function ask(text, ok, value = null) {
    return new Promise((resolve) => (question = { text, ok, value, resolve }))
  }
  function answered(e) {
    const { value, resolve } = question
    question = null
    menuFocus()
    resolve(e.currentTarget.returnValue === 'ok' ? (value ?? true) : null)
  }
  const modal = (d) => d.showModal()

  // Redrawing the message drops the focus of a button in it; keep it in the pane.
  function holdFocus() {
    if (!mainEl?.contains(document.activeElement)) return
    tick().then(() => document.activeElement === document.body && mainEl.focus({ preventScroll: true }))
  }

  // Show the headers at once; the body follows when it has downloaded.
  let openRequest = 0
  async function open(m, member = false) {
    if (!(await leave())) return
    view = 'reader'
    memberOpen = member
    const request = ++openRequest
    const wasRead = m.read
    holdFocus()
    msg = { ...$state.snapshot(m), html: '', labels: [], loading: true }
    if (!thread.some((t) => t.id === m.id)) thread = []
    const gen = generation
    const grouped = q.threads
    const scope = from
    Thread(m.id).then(async (t) => {
      if (request !== openRequest || generation !== gen || msg?.id !== m.id) return
      thread = t ?? []
      // A grouped row opens the whole conversation, so all of it counts as read.
      const unread = thread.filter((t) => !t.read && t.id !== m.id).map((t) => t.id)
      if (grouped && unread.length) {
        const members = new Set((await ThreadMembers([m.id], scope)) ?? [])
        const scoped = unread.filter((id) => members.has(id))
        if (scoped.length && request === openRequest && generation === gen) {
          await SetFlags(scoped, '\\Seen', true)
          if (request === openRequest && generation === gen && msg?.id === m.id) thread = thread.map((t) => scoped.includes(t.id) ? { ...t, read: true } : t)
          counts()
        }
      }
    }).catch((e) => fail("Couldn't mark conversation read. " + e))
    let full
    try {
      full = await Open(m.id, false)
    } catch (e) {
      // Keep the headers, so the message can be triaged while offline.
      if (msg?.id === m.id) msg = { ...msg, loading: false, error: "Couldn't download this message. " + e }
      return
    }
    if (request === openRequest && msg?.id === m.id) { // unless another message was opened meanwhile
      holdFocus()
      msg = { ...full, read: wasRead ? msg.read : full.read, flagged: msg.flagged } // t or s may have been pressed while it downloaded
    }
    if (!wasRead) {
      m.read = full.read
      counts()
    }
  }
  const retry = () => open(items.find((m) => m.id === msg.id) ?? msg, memberOpen)

  function step(d) {
    const i = items.findIndex((m) => m.id === msg?.id)
    const next = items[i + d] ?? (i < 0 ? items[0] : null)
    if (next) {
      open(next)
      if (listEl?.contains(document.activeElement)) focusRow(next.id)
      else listEl?.querySelector(`[data-id="${next.id}"]`)?.scrollIntoView({ block: 'nearest' })
    }
    if (more && i + d >= items.length - 5) load(false)
  }

  // Click opens; Ctrl+click toggles one row; Shift+click selects a range.
  function pick(m, e) {
    const result = selectMessage(items, selected, anchor, msg?.id, m, e)
    anchor = result.anchor
    if (result.open) open(m)
  }
  function toggle(m, e = {}) {
    anchor = selectMessage(items, selected, anchor, msg?.id, m, e, true).anchor
  }
  function openRow(m) {
    selected.clear()
    anchor = m.id
    open(m)
  }

  // What an action applies to: the selection, else the open message.
  const targets = () => (selected.size ? [...selected] : msg ? [msg.id] : [])
  const rowsOf = (ids) => {
    const idsSet = new Set(ids)
    const rows = items.filter((m) => idsSet.has(m.id))
    return rows.length || !msg ? rows : [msg]
  }

  // Take rows out of the list straight away and open the next one; the server catches up.
  function takeOut(ids) {
    const gone = new Set(ids)
    const i = items.findIndex((m) => gone.has(m.id))
    const openGone = msg && gone.has(msg.id)
    const active = document.activeElement
    const held = listEl?.contains(active) || mainEl?.contains(active)
    items = items.filter((m) => !gone.has(m.id))
    selected.clear()
    const next = items[i] ?? items[i - 1]
    if (openGone) next ? open(next) : (msg = null)
    if (held && next) focusRow(openGone ? next.id : msg?.id ?? next.id) // keep the keyboard in the list
    if (more && items.length < 30) load(false)
  }

  const when = (t) => new Date(t * 1000).toLocaleString([], { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })
  const done = {
    archive: () => 'Archived', trash: () => 'Moved to Trash', spam: () => 'Marked as spam', notspam: () => 'Moved to Inbox',
    move: (to) => `Moved to ${label(to)}`, label: (to) => `Added label ${label(to)}`, forever: () => 'Deleted forever',
    snooze: (t) => `Snoozed until ${when(t)}`,
  }

  const failed = {
    archive: () => 'archive', trash: () => 'delete', spam: () => 'mark as spam', notspam: () => 'move to Inbox',
    move: (to) => `move to ${label(to)}`, label: (to) => `add label ${label(to)}`, forever: () => 'delete forever',
    snooze: () => 'snooze',
  }

  // Grouped rows act on their whole conversation: its messages in the folder
  // being viewed (scope ''), or anywhere outside Trash and Spam.
  async function widen(ids, scope = from, grouped = q.threads) {
    if (!grouped || !ids.length) return ids
    const all = (await ThreadMembers(ids, scope)) ?? []
    return all.length ? all : ids
  }

  let choosing = false // act is still finding a conversation's messages
  async function act(kind, to = '', ids = targets()) {
    if (!ids.length || choosing) return
    choosing = true
    const source = from
    const memberId = msg?.id
    const member = !selected.size && memberOpen && ids.length === 1 && ids[0] === memberId
    let src = member ? '' : source
    const memberLabels = member ? [...(msg?.labels ?? [])] : []
    const grouped = !member && q.threads
    const gen = generation
    const key = queryKey()
    try {
      if (member && kind !== 'label') {
        const labels = memberLabels.length ? memberLabels : (await Open(memberId, false)).labels ?? []
        src = memberSource(labels, source)
        if (!src) throw new Error('No source folder found for this message.')
      }
      ids = await widen(ids, kind === 'label' ? '' : src, grouped)
    } catch (e) {
      return fail(`Couldn't ${failed[kind](to)}. ${e}`)
    } finally {
      choosing = false
    }
    const n = ids.length
    if (kind === 'forever' && !(await ask(`Delete ${n === 1 ? 'this message' : `${n} messages`} forever? This can't be undone.`, 'Delete forever'))) return
    if (gen !== generation || key !== queryKey()) return
    const wasOpen = n === 1 && msg?.id === ids[0]
    if (kind !== 'label') {
      for (const id of ids) hidden.set(id, null)
      takeOut(ids)
    }
    const finished = () => kind !== 'label' && ids.forEach((id) => hidden.set(id, loads))
    let moved = null
    try {
      if (kind === 'archive') moved = await Archive(ids, src)
      else if (kind === 'trash') moved = await Trash(ids, src)
      else if (kind === 'spam') moved = await Spam(ids, src)
      else if (kind === 'notspam') moved = await Move(ids, src, roleFolder('inbox'))
      else if (kind === 'move') moved = await Move(ids, src, to)
      else if (kind === 'label') moved = await AddLabel(ids, to)
      else if (kind === 'forever') await DeleteForever(ids, src)
      else if (kind === 'snooze') moved = await Snooze(ids, to)
    } catch (e) {
      finished()
      fail(`Couldn't ${failed[kind](to)}. ${e}`)
      load(true, true)
      return counts()
    }
    finished()
    counts()
    // Another folder may have loaded without these rows, or a conversation lost the row its other messages show under.
    if (key !== queryKey() || (member && q.threads)) load(true, true)
    const partialError = moved?.find((m) => m.error)?.error
    moved = moved?.filter((m) => !m.error)
    const undo = moved?.length && moved.every((m) => m.uid)
    const chip = (on) => {
      if (kind !== 'label' || !msg || !ids.includes(msg.id)) return
      const rest = (msg.labels ?? []).filter((l) => l !== to)
      msg.labels = on ? [...rest, to] : rest
    }
    if (!partialError && !msg?.labels?.includes(to)) chip(true)
    const undoIt = async () => {
      const at = openRequest
      try {
        await Undo(moved)
        chip(false)
      } catch (e) {
        fail("Couldn't undo. " + e)
      }
      counts()
      await load(true, true)
      if (at !== openRequest || picker || snoozing) return // reading something else by now
      const back = wasOpen && kind !== 'label' && view === 'reader' && items.find((m) => m.id === ids[0])
      if (back) {
        open(back)
        listEl?.contains(document.activeElement) ? focusRow(back.id) : reveal()
      }
    }
    if (partialError) {
      load(true, true)
      if (undo) flash('Some messages could not be changed: ' + partialError, 'Undo (z)', undoIt)
      else fail('Some messages could not be changed: ' + partialError)
    } else flash(`${done[kind](to)}${n > 1 ? `: ${n} messages` : ''}.`, undo && 'Undo (z)', undoIt)
  }

  async function flag(flag, key, value) {
    let ids = targets()
    if (!ids.length) return
    const rows = rowsOf(ids)
    const grouped = !selected.size && memberOpen ? false : q.threads
    const gen = generation
    const keyBefore = queryKey()
    value ??= rows.some((m) => !m[key])
    try {
      if (key === 'read' || !value) ids = await widen(ids, key === 'read' ? from : '', grouped) // a star goes on the one message, as in Gmail
      if (gen !== generation || keyBefore !== queryKey()) return
      await SetFlags(ids, flag, value)
    } catch (e) {
      return fail(`Couldn't ${key === 'read' ? (value ? 'mark read' : 'mark unread') : value ? 'star' : 'unstar'}. ${e}`)
    }
    for (const m of rows) m[key] = value
    if (generation === gen && msg && ids.includes(msg.id)) msg[key] = value
    if (key === 'read') counts()
  }
  const setRead = (value) => flag('\\Seen', 'read', value)
  const setStar = (value) => flag('\\Flagged', 'flagged', value)
  async function star(m) {
    const on = !m.flagged
    const show = (v) => {
      m.flagged = v
      if (msg?.id === m.id) msg.flagged = v
    }
    show(on)
    try {
      await SetFlags(on ? [m.id] : await widen([m.id], ''), '\\Flagged', on)
    } catch (e) {
      show(!on)
      fail(`Couldn't ${on ? 'star' : 'unstar'}. ${e}`)
    }
  }

  async function save() {
    if (!msg) return
    try {
      flash('Saved to ' + (await SaveEmail(msg.id, !!msg.imagesAllowed)))
    } catch (e) {
      fail("Couldn't save. " + e)
    }
  }

  async function loadImages(always) {
    try {
      const id = msg.id
      const sender = msg.fromAddr
      if (always) {
        await AllowImages(sender)
        flash('Images will always load for ' + sender + '. Remove the sender in Settings to undo this.')
      }
      const full = await Open(id, true)
      if (msg?.id !== id) return // another message was opened meanwhile
      holdFocus()
      msg = { ...full, read: msg.read, flagged: msg.flagged }
    } catch (e) {
      fail("Couldn't load images. " + e)
    }
  }

  async function unsubscribe() {
    const m = msg
    const who = m.fromName || m.fromAddr
    if (m.oneClick && !(await ask(`Unsubscribe from ${who}? Lightmail checks the signed headers before sending a request.`, 'Unsubscribe'))) return
    try {
      flash((await Unsubscribe(m.id)) ? `Asked ${who} to unsubscribe you.` : 'Opened the unsubscribe link; finish there.')
    } catch (e) {
      fail("Couldn't unsubscribe. " + e)
    }
  }

  // Snooze presets, as Unix seconds: later today, tomorrow, the weekend and next week, at Gmail's times.
  function presets() {
    const at = (days, hour) => {
      const d = new Date()
      d.setDate(d.getDate() + days)
      d.setHours(hour, 0, 0, 0)
      return Math.floor(d / 1000)
    }
    const day = new Date().getDay()
    return [
      at(0, 18) > Date.now() / 1000 + 3600 && ['Later today', at(0, 18)],
      ['Tomorrow', at(1, 8)],
      day >= 1 && day <= 4 && ['This weekend', at(6 - day, 8)],
      ['Next week', at((8 - day) % 7 || 7, 8)],
    ].filter(Boolean)
  }
  function snoozed(e) {
    const v = e.currentTarget.returnValue
    snoozing = false
    const t = v === 'custom' ? Math.floor(new Date(snoozeAt) / 1000) : +v
    if (t) act('snooze', t)
  }

  async function attachment(i, open) {
    try {
      if (open) return await OpenAttachment(msg.id, i)
      const path = await SaveAttachment(msg.id, i)
      if (path) flash('Saved to ' + path)
    } catch (e) {
      fail(`Couldn't ${open ? 'open' : 'save'} the attachment. ` + e)
    }
  }

  // Keys follow Gmail where Gmail has one.
  const archive = () => role !== 'trash' && role !== 'junk' && role !== 'all' && act('archive')
  const remove = () => act(role === 'trash' || role === 'junk' ? 'forever' : 'trash')
  const spam = () => act(role === 'junk' ? 'notspam' : 'spam')
  const snooze = () => role === 'inbox' && targets().length && ((snoozeAt = ''), (snoozing = true)) // Inbox only: snoozed mail comes back to the Inbox
  function setThreads(v) {
    q.threads = v
    try { localStorage.setItem('threads', JSON.stringify(v)) } catch {}
  }

  let actions = $derived.by(() => {
    const rows = rowsOf(selected.size ? [...selected] : msg ? [msg.id] : [])
    const a = []
    if (role === 'trash') a.push(['Delete forever', '#', remove], ['Move to Inbox', '', () => act('move', roleFolder('inbox'))])
    else if (role === 'junk') a.push(['Not spam', '!', spam], ['Delete forever', '#', remove])
    else {
      if (role !== 'all') a.push(['Archive', 'e', archive])
      if (role === 'inbox') a.push(['Snooze…', 'b', snooze])
      a.push(['Delete', '#', remove], ['Spam', '!', spam])
    }
    a.push(
      ['Move to…', 'v', () => (picker = 'move')],
      ['Label…', 'c', () => (picker = 'label')],
      rows.some((m) => !m.read) ? ['Mark read', 't', () => setRead(true)] : ['Mark unread', 't', () => setRead(false)],
      rows.some((m) => !m.flagged) ? ['Star', 's', () => setStar(true)] : ['Unstar', 's', () => setStar(false)],
    )
    return a.map(([label, key, run]) => ({ label, key, run }))
  })

  let pickable = $derived(
    folders
      .filter((f) => f.name !== from && f.role !== 'all' && f.role !== 'important' && f.role !== 'flagged' && f.role !== 'drafts')
      .map((f) => ({ name: f.name, label: nameOf(f) }))
      .sort((a, b) => a.label.localeCompare(b.label)),
  )

  let lastPick = $state({}) // the folder last used by Move and by Label, offered first
  const lastFirst = (fs, last) => [...fs.filter((f) => f.name === last), ...fs.filter((f) => f.name !== last)]

  // Drag rows onto a folder: drop moves there, Ctrl+drop adds the label.
  // Trash, Spam and All Mail run delete, spam and archive.
  const DT = 'application/x-lightmail-ids'
  function dragstart(e, m) {
    const ids = selected.has(m.id) ? [...selected] : [m.id]
    e.dataTransfer.setData(DT, JSON.stringify(ids))
    e.dataTransfer.effectAllowed = 'copyMove'
    chipEl.textContent = ids.length === 1 ? m.subject || '1 message' : `${ids.length} messages`
    e.dataTransfer.setDragImage(chipEl, -14, -10)
  }
  function dragover(e, f) {
    if (!e.dataTransfer.types.includes(DT) || f.name === from) return
    e.preventDefault()
    e.dataTransfer.dropEffect = e.ctrlKey && !f.role ? 'copy' : 'move'
    dropOn = f.name
  }
  function dropped(e, f) {
    e.preventDefault()
    dropOn = ''
    const ids = JSON.parse(e.dataTransfer.getData(DT) || '[]')
    if (f.role === 'trash') act('trash', '', ids)
    else if (f.role === 'junk') act('spam', '', ids)
    else if (f.role === 'all' || f.role === 'archive') act('archive', '', ids)
    else act(e.ctrlKey && !f.role ? 'label' : 'move', f.name, ids)
  }

  // Labels: create, rename (nested ones follow, as in Gmail) and delete.
  async function labelOp(what, fn) {
    try {
      await fn()
      await counts()
    } catch (e) {
      fail(`Couldn't ${what}. ${e}`)
    }
  }
  let menuFrom = null // what opened the label menu; gets the focus back
  function menuFocus() {
    tick().then(() => {
      if (question || document.activeElement !== document.body) return
      menuFrom?.focus()
      menuFrom = null
    })
  }
  function menuKey(e) {
    const d = { ArrowDown: 1, ArrowUp: -1 }[e.key]
    if (!d) return
    e.preventDefault()
    const all = [...e.currentTarget.children]
    all[(all.indexOf(e.target) + d + all.length) % all.length].focus()
  }
  function openMenu(e, path, folder) {
    e.preventDefault()
    e.stopPropagation()
    menuFrom = e.currentTarget
    const z = look.scale / 100 // app zoom scales left/top too; clientX/Y are already zoomed
    menu = { x: e.clientX / z, y: e.clientY / z, path, folder }
  }
  async function newLabel(parent = '') {
    const n = (await ask(parent ? `New label inside ${parent}` : 'New label', 'Create', ''))?.trim()
    if (n) labelOp('create the label', () => CreateLabel(parent ? `${parent}/${n}` : n))
  }
  async function renameLabel(old) {
    const n = (await ask('Rename label', 'Rename', old))?.trim()
    if (!n || n === old) return
    labelOp('rename the label', async () => {
      await RenameLabel(old, n)
      if (q.label === old || q.label.startsWith(old + '/')) q.label = n + q.label.slice(old.length)
    })
  }
  async function deleteLabel(name) {
    if (!(await ask(`Delete the label ${name}? Its messages keep their other labels and stay in All Mail.`, 'Delete label'))) return
    labelOp('delete the label', async () => {
      await DeleteLabel(name)
      if (q.label === name) go(roleFolder('inbox'))
    })
  }

  // Ctrl+Shift +/-/0 zooms the whole app; plain Ctrl +/-/0 (and Ctrl+wheel) only the message.
  const zoomKeys = { Equal: 1, NumpadAdd: 1, Minus: -1, NumpadSubtract: -1, Digit0: 0, Numpad0: 0 }
  const readerZooms = [50, 67, 80, 90, 100, 110, 125, 150, 175, 200]
  const zoomStep = (levels, cur, d) => {
    const i = levels.indexOf(cur)
    return d === 0 ? 100 : levels[Math.min(Math.max((i < 0 ? levels.indexOf(100) : i) + d, 0), levels.length - 1)]
  }
  const zoomApp = (d) => setLook({ scale: zoomStep(zooms, look.scale, d) })
  let readerZoom = $state(100)
  function zoomReader(d) {
    readerZoom = zoomStep(readerZooms, readerZoom, d)
    clearTimeout(zoomReader.timer)
    zoomReader.timer = setTimeout(() => SetReaderZoom(readerZoom), 250)
  }

  // Folders in sidebar order: shown ones for g 1–9, all of them for the Go to picker.
  const order = (rows) => [
    ...system.map((f) => f.name),
    ...(system.some((f) => f.role === 'all') ? [] : ['']),
    ...rows.filter((r) => r.folder).map((r) => r.path),
    ...bin.map((f) => f.name),
  ]
  let sideOrder = $derived(order(tree))

  // Space pages through the open message, then moves to the next one.
  function page(d) {
    const el = mainEl
    if (!el || !msg) return d > 0 && step(1)
    if (d > 0 && el.scrollTop + el.clientHeight >= el.scrollHeight - 2) return step(1)
    const header = el.querySelector('.sheet > header')
    const head = header && getComputedStyle(header).position === 'sticky' ? header.offsetHeight : 0 // pinned, covers the top
    el.scrollBy({ top: d * (el.clientHeight - head) * 0.85 })
  }

  let gPending = false
  function onkey(e) {
    if ((e.ctrlKey || e.metaKey) && !e.altKey && e.code in zoomKeys) {
      if (e.shiftKey) zoomApp(zoomKeys[e.code])
      else if (view === 'reader' && msg) zoomReader(zoomKeys[e.code])
      else return
      return e.preventDefault()
    }
    if (picker || document.querySelector('dialog[open]')) return
    if (e.ctrlKey && !e.altKey && !e.shiftKey && e.key === ',') {
      e.preventDefault()
      gPending = false
      view = 'settings'
      return
    }
    if (menu && e.key === 'Escape') return (menu = null)
    if (e.target?.closest?.('input, textarea, select')) {
      if (e.key === 'Escape') e.target === searchEl && q.search ? (q.search = '') : e.target.blur()
      if (e.target === searchEl && (e.key === 'Enter' || e.key === 'ArrowDown')) {
        e.preventDefault()
        toResults()
      }
      return
    }
    // Space presses a control reached with the keyboard; after a mouse click it still pages.
    if (e.key === ' ' && e.target?.matches?.('button:focus-visible, a:focus-visible')) return
    if ((e.ctrlKey || e.metaKey) && e.key === 'a' && view === 'reader') {
      e.preventDefault()
      for (const m of items) selected.add(m.id)
      return
    }
    if ((e.ctrlKey || e.metaKey) && e.key === 'f') {
      e.preventDefault()
      return searchEl?.focus()
    }
    if (e.ctrlKey || e.metaKey || e.altKey) return
    if (gPending) {
      gPending = false
      e.preventDefault() // or the f of g f lands in the picker it opens
      if (e.key === 'i' && roleFolder('inbox')) go(roleFolder('inbox'))
      if (e.key === 's') view = 'settings'
      if (e.key === 'f' || e.key === 'l') picker = 'go'
      if (e.key >= '1' && e.key <= '9' && sideOrder[e.key - 1] !== undefined) go(sideOrder[e.key - 1])
      return
    }
    // The rest would act on a message Settings is covering.
    if (view === 'settings' && !['Escape', 'g', '?', 'r', 'z'].includes(e.key)) return
    const keys = {
      j: () => step(1),
      k: () => step(-1),
      f: () => step(1), // f / d: next / previous, for the left hand
      d: () => step(-1),
      ' ': () => page(e.shiftKey ? -1 : 1),
      x: () => msg && toggle(msg),
      e: archive,
      '#': remove,
      Delete: remove,
      '!': spam,
      v: () => targets().length && (picker = 'move'),
      l: () => targets().length && (picker = 'label'),
      c: () => targets().length && (picker = 'label'),
      t: () => setRead(),
      T: () => setLook({ layout: look.layout === 'table' ? 'cards' : 'table' }),
      C: () => setThreads(!q.threads),
      b: snooze,
      z: () => toast?.action && runToast(),
      s: () => setStar(),
      I: () => setRead(true),
      U: () => setRead(false),
      S: save,
      r: Sync,
      '/': () => searchEl?.focus(),
      g: () => (gPending = true),
      '?': () => helpEl.showModal(),
      Escape: () => (view === 'settings' ? ready && back() : selected.size ? selected.clear() : (q.search = '')),
    }
    if (keys[e.key]) {
      e.preventDefault()
      keys[e.key]()
    }
  }

  // The ? sheet. Keep in step with the README table.
  const keyHelp = [
    ['f / j', 'Next message'], ['d / k', 'Previous message'], ['Space / Shift+Space', 'Page through the message, then open the next'],
    ['e', 'Archive'], ['b', 'Snooze (in the Inbox)'], ['# / Delete', 'Delete (in Trash or Spam: delete forever)'], ['!', 'Report spam (in Spam: not spam)'],
    ['z', 'Undo, while its toast is showing; again undoes the action before'], ['v', 'Move to…'], ['c / l', 'Add label…'], ['s', 'Star or unstar'],
    ['t', 'Mark read or unread'], ['Shift+I / Shift+U', 'Mark read / unread'], ['x', 'Select the open message'], ['Ctrl+A / Esc', 'Select all loaded messages / clear the selection, then the search'], ['Ctrl+click / Shift+click', 'Select one more / a range'],
    ['Ctrl+F / /', 'Search all mail; Enter goes to the results'], ['g 1 … g 9', 'Open the nth folder in the sidebar'], ['g f / g l', 'Go to any folder or label'],
    ['g i', 'Inbox'], ['Ctrl+, / g s', 'Settings'], ['Shift+T', 'Switch between Cards and Table'], ['Shift+C', 'Group conversations or list every message'], ['r', 'Sync now'],
    ['Shift+S', 'Save the message as HTML'], ['Ctrl+Plus / Minus / 0', 'Zoom the message'], ['Ctrl+Shift+Plus / Minus / 0', 'Zoom the whole app'],
    ['Click / Shift+click a heading', 'Sort by that column / add it as another level'], ['Right-click or Menu key on a label', 'Rename, delete or create a label inside it'],
  ]

  // Open the label menu leftward or upward when it would run off the window.
  function flip(el) {
    el.querySelector('button')?.focus() // so the Menu key and Shift+F10 leave you in it
    const r = el.getBoundingClientRect()
    el.style.transform = `translate(${r.right > innerWidth ? '-100%' : 0}, ${r.bottom > innerHeight ? '-100%' : 0})`
    return { destroy: menuFocus }
  }

  // Density, layout and text size apply straight away, so Settings can preview them live.
  let look = $state({ density: 'comfortable', layout: 'cards', scale: 100 })
  function appearance(l) {
    look = { density: l.density || 'comfortable', layout: l.layout === 'table' ? 'table' : 'cards', scale: l.scale || 100 }
    const root = document.documentElement
    root.dataset.density = look.density
    root.style.zoom = look.scale / 100
    root.style.setProperty('--scale', look.scale / 100)
  }
  function setLook(change) {
    appearance({ ...look, ...change })
    clearTimeout(setLook.timer)
    setLook.timer = setTimeout(() => SetAppearance(look.density, look.layout, look.scale), 250)
  }

  onMount(async () => {
    const cfg = await GetConfig()
    appearance(cfg)
    readerZoom = cfg.readerZoom || 100
    ready = !!cfg.password && !!cfg.labels?.length
    if (!ready) view = 'settings'
    counts()
    sync = await GetSyncStatus() // the first sync starts before this page listens
    if (sync.error && !sync.running) syncFailed((syncError = sync.error))
    return EventsOn('sync', (s) => {
      sync = s
      if (!s.running) {
        if (s.error && s.error !== syncError) syncFailed(s.error)
        if (!s.error && trouble?.sync) trouble = null
        syncError = s.error
        syncedAt = new Date()
      }
      if (!s.running || items.length < 100 || (s.count && s.label === q.label)) {
        counts()
        load(true, true)
      }
    })
  })
</script>

<svelte:window onkeydown={onkey} onclick={() => (menu = null)} />

{#snippet folderRow(f, text)}
  {@const on = view === 'reader' && q.label === f.name && !q.search}
  <button class="row" class:on aria-current={on ? 'page' : undefined} class:drop={dropOn === f.name} title={f.name}
    onclick={() => go(f.name)} ondragover={(e) => dragover(e, f)} ondragleave={() => dropOn === f.name && (dropOn = '')}
    ondrop={(e) => dropped(e, f)} oncontextmenu={(e) => !f.role && openMenu(e, f.name, f)}>
    <span>{text}</span>{#if f.unread && !noCount.has(f.role)}<span class="n">{f.unread}</span>{/if}
  </button>
{/snippet}

<div class="app" class:wide={view !== 'reader'} class:table={look.layout === 'table'}>
  <nav class="side">
    <div class="split x" use:resize={{ name: '--side-w', min: 150, max: 480, label: 'Resize the sidebar' }}></div>
    <div class="scroll">
      {#if ready || folders.length}
      {#each system as f (f.name)}
        <div class="branch">{@render folderRow(f, nameOf(f))}</div>
      {/each}
      {#if !system.some((f) => f.role === 'all')}
        <div class="branch">
          <button class="row" class:on={view === 'reader' && !q.label && !q.search} onclick={() => go('')}><span>All mail</span></button>
        </div>
      {/if}
      <div class="labels-head">
        <span class="muted">Labels</span>
        <button onclick={() => newLabel()} title="New label" aria-label="New label">+</button>
      </div>
      {#if tree.length}
        {#each tree as r (r.path)}
          <div class="branch tree" style:--depth={r.depth}>
            {#if r.kids}
              <button class="twisty" aria-expanded={!collapsed.has(r.path)} aria-label="{collapsed.has(r.path) ? 'Expand' : 'Collapse'} {r.path}"
                class:shut={collapsed.has(r.path)} onclick={() => fold(r.path)}>›</button>
            {/if}
            {#if r.folder}{@render folderRow(r.folder, r.text)}{:else}<span class="row virtual" role="presentation" oncontextmenu={(e) => openMenu(e, r.path, null)}>{r.text}</span>{/if}
            <button class="more" aria-label="Options for {r.path}" title="Rename, delete or create a label inside (or right-click)" onclick={(e) => openMenu(e, r.path, r.folder)}>⋯</button>
          </div>
        {/each}
      {/if}
      {#if bin.length}
        <div class="gap"></div>
        {#each bin as f (f.name)}
          <div class="branch">{@render folderRow(f, nameOf(f))}</div>
        {/each}
      {/if}

      <div class="senders-head">
        <span class="muted">Senders</span>
        <input placeholder="Find a sender" aria-label="Find a sender" bind:value={senderFilter} />
      </div>
      {#each visibleSenders as s (s.key)}
        <button class="row sender" class:on={q.sender === s.key} title={s.key}
          onclick={async () => (await leave()) && ((q.sender = q.sender === s.key ? '' : s.key), (view = 'reader'))}>
          <span>{s.name}</span>{#if s.unread}<span class="n">{s.unread}</span>{/if}
        </button>
      {/each}
      {/if}
    </div>

    <div class="foot">
      <button class="row" class:on={view === 'settings'} onclick={() => (view = 'settings')} title="Settings (Ctrl+, or g s)">Settings</button>
      <button class="row" onclick={() => helpEl.showModal()} title="Keyboard shortcuts (?)">Keyboard shortcuts</button>
      {#if ready}<div class="sync">
        <span class="muted" class:warn={sync.error && !sync.running} title={sync.error || null} role="status">
          {#if sync.running}Syncing{sync.label ? ` ${label(sync.label)}` : ''}… {sync.count ? `${sync.count} new` : ''}
          {:else if sync.error}Sync failed: {sync.error}
          {:else if syncedAt}Synced {syncedAt.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}
          {/if}
        </span>
        <button onclick={Sync} disabled={sync.running} title="Sync now (r)">Sync now</button>
      </div>{/if}
    </div>
  </nav>

  {#if view === 'reader'}
    <section class="list">
      {#if look.layout === 'table'}
        <div class="split y" use:resize={{ name: '--list-h', min: 120, max: 2000, y: true, label: 'Resize the message list' }}></div>
      {:else}
        <div class="split x" use:resize={{ name: '--list-w', min: 260, max: 1000, label: 'Resize the message list' }}></div>
      {/if}
      <div class="tools">
        <input type="search" placeholder="Search all mail" aria-label="Search all mail" bind:this={searchEl} bind:value={q.search} />
        <button class="threads" class:on={q.threads} aria-pressed={q.threads} title="Group conversations (Shift+C)" aria-label="Group conversations"
          onclick={() => setThreads(!q.threads)}>
          <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true"><path d="M1.5 3h10M1.5 6h10M4.5 10h10M4.5 13h10" stroke="currentColor" stroke-width="1.3" fill="none" /></svg>
        </button>
        <div class="layout" role="radiogroup" aria-label="Layout">
          {#each [['cards', 'Cards beside the message', 'M2 3h12M2 6h8M2 10h12M2 13h8'], ['table', 'Table above the message', 'M1.5 3h13M1.5 6.5h13M1.5 10h13M1.5 13.5h13M5.5 1.5v13']] as [v, text, d]}
            <button role="radio" aria-checked={look.layout === v} aria-label={text} title={text} class:on={look.layout === v}
              onclick={() => setLook({ layout: v })}>
              <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true"><path {d} stroke="currentColor" stroke-width="1.3" fill="none" /></svg>
            </button>
          {/each}
        </div>
      </div>
      {#if q.search || q.sender}
        <div class="scope">
          <span>{q.search || !q.label ? 'All mail' : label(q.label)}</span>
          {#if q.search}<button onclick={() => (q.search = '')} title="Clear the search">“{q.search}” ×</button>{/if}
          {#if q.sender}<button onclick={() => (q.sender = '')} title="Show every sender">from {senders.find((s) => s.key === q.sender)?.name || q.sender} ×</button>{/if}
          <span class="n" title="Messages loaded">{items.length}{more ? '+' : ''}</span>
        </div>
      {/if}
      <MailList {items} {selected} current={msg?.id} bind:el={listEl} onpick={pick} onopen={openRow} ontoggle={toggle} onstar={star} ondragstart={dragstart}
        table={look.layout === 'table'} sort={q.sort} onsort={(s) => { q.sort = s; localStorage.setItem('sort', JSON.stringify(s)) }}
        onscrolled={prefetch} onmore={() => more && load(false)}>
        {#snippet empty()}
          {#if pageBusy}{' '}
          {:else if q.search}Nothing matches{q.sender ? ' from this sender' : ''}. Search looks at subjects, senders and the text of downloaded messages; Gmail's from: and has: don't work here.
          {:else if q.sender}Nothing from this sender here.
          {:else if sync.error && !sync.running}Nothing to show, and the last sync failed: {sync.error}
          {:else if sync.running}Fetching your mail…
          {:else if !folders.length}No mail here yet. Pick your folders in Settings, then sync.
          {:else}Nothing in {q.label ? label(q.label) : 'All mail'}.{/if}
        {/snippet}
      </MailList>
    </section>
  {/if}

  <main class="main" bind:this={mainEl} tabindex="-1">
    {#if view === 'settings'}
      <Settings onsaved={() => { ready = true; view = 'reader'; Sync() }} onback={ready ? back : null} {look} onlook={setLook} bind:dirty={settingsDirty} />
    {:else if selected.size > 1 || (selected.size && !selected.has(msg?.id))}
      <div class="bulk">
        <h1>{selected.size} selected</h1>
        {#if more && selected.size >= items.length}<p class="muted">Only loaded messages are selected; scroll the list to load more.</p>{/if}
        <div class="actions">
          {#each actions as a (a.key || a.label)}<button onclick={a.run} title={a.key ? `${a.label} (${a.key})` : a.label}>{a.label}</button>{/each}
        </div>
        <button class="muted" onclick={() => selected.clear()} title="Clear selection (Esc)">Clear selection</button>
      </div>
    {:else if msg}
      {#key `${msg.id}:${msg.blocked}:${msg.loading}`}
        <Reader {msg} {onkey} zoom={readerZoom} onzoom={zoomReader} {thread} onthread={(m) => open(m, true)} onunsubscribe={unsubscribe}
          {actions} onsave={save} onattach={attachment} onimages={loadImages} onerror={fail} onretry={retry}
          chips={(msg.labels ?? []).filter((l) => l !== from).map(label)} />
      {/key}
    {:else}
      <p class="empty muted">Pick a message {look.layout === 'table' ? 'above' : 'on the left'}, or press f. Press ? for every key.</p>
    {/if}
  </main>

  {#if picker}
    <Picker title={{ move: 'Move to', label: 'Add label', go: 'Go to' }[picker]}
      folders={picker === 'go' ? order(allTree).map((name) => ({ name, label: name ? label(name) : 'All mail' }))
        : lastFirst(picker === 'move' ? pickable : pickable.filter((f) => !byName[f.name]?.role), lastPick[picker])}
      onclose={() => (picker = null)} onpick={(name) => { const kind = picker; picker = null; if (kind === 'go') return go(name); lastPick[kind] = name; act(kind, name) }} />
  {/if}

  <!-- Always present, so screen readers announce text that appears in it. -->
  <div class="toasts" role="status">
    {#if toast}
      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div class="toast" onmouseenter={() => clearTimeout(flash.t)} onmouseleave={later} onfocusin={() => clearTimeout(flash.t)} onfocusout={later}>
        <span title={toast.text}>{toast.text}</span>
        {#if toast.action}<button onclick={runToast}>{toast.action}</button>{/if}
      </div>
    {/if}
    {#if trouble}
      <div class="toast error" role="alert">
        <span title={trouble.text}>{trouble.text}</span>
        <button onclick={settle}>{trouble.action}</button>
      </div>
    {/if}
  </div>

  {#if menu}
    <div class="menu" role="menu" tabindex="-1" onkeydown={menuKey} onfocusout={(e) => e.relatedTarget && !e.currentTarget.contains(e.relatedTarget) && (menu = null)} use:flip style:left="{menu.x}px" style:top="{menu.y}px">
      <button role="menuitem" onclick={() => newLabel(menu.path)}>New label inside…</button>
      {#if menu.folder}
        <button role="menuitem" onclick={() => renameLabel(menu.path)}>Rename…</button>
        <button role="menuitem" onclick={() => deleteLabel(menu.path)}>Delete label</button>
      {/if}
    </div>
  {/if}

  {#if question}
    <dialog class="ask" use:modal onclose={answered}>
      <form method="dialog">
        <p>{question.text}</p>
        {#if question.value != null}<input bind:value={question.value} aria-label={question.text} />{/if}
        <div class="buttons">
          <button type="button" onclick={(e) => e.currentTarget.closest('dialog').close()}>Cancel</button>
          <button class="primary" value="ok">{question.ok}</button>
        </div>
      </form>
    </dialog>
  {/if}

  {#if snoozing}
    <!-- Every button submits; its value is the wake time, or "custom" for the field. -->
    <dialog class="ask" use:modal onclose={snoozed} aria-label="Snooze">
      <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
      <form method="dialog" onkeydown={(e) => e.target.tagName !== 'INPUT' && e.currentTarget.querySelectorAll('.presets button')[e.key - 1]?.click()}>
        <p>Snooze until</p>
        <div class="presets">
          {#each presets() as [text, t], i}<button value={t}><span><span class="muted">{i + 1}</span>&ensp;{text}</span><span class="muted">{when(t)}</span></button>{/each}
        </div>
        <label class="pick-time">Pick a date and time <input type="datetime-local" bind:value={snoozeAt} /></label>
        <p class="muted hint">Lightmail must be running for snoozed mail to come back; if it's closed, the mail returns when you next open it.</p>
        <div class="buttons">
          <button type="button" onclick={(e) => e.currentTarget.closest('dialog').close()}>Cancel</button>
          <button class="primary" value="custom" disabled={!snoozeAt}>Snooze</button>
        </div>
      </form>
    </dialog>
  {/if}

  <dialog class="help" bind:this={helpEl} aria-label="Keyboard shortcuts" onclick={(e) => e.target === e.currentTarget && helpEl.close()}>
    <div>
      <h2>Keyboard shortcuts</h2>
      <table>
        <tbody>{#each keyHelp as [k, what]}<tr><td><kbd>{k}</kbd></td><td>{what}</td></tr>{/each}</tbody>
      </table>
      <p class="muted">In Move, Label and Go to, type to filter, Tab through the folders and Space to pick. Esc closes.</p>
    </div>
  </dialog>

  <div class="dragchip" bind:this={chipEl} aria-hidden="true"></div>
</div>

<style>
  .app {
    display: grid;
    /* Dragged widths give way when the window is small or zoomed. */
    --side: min(var(--side-w), calc(22vw / var(--scale, 1)));
    grid-template-columns: var(--side) min(var(--list-w), calc(46vw / var(--scale, 1))) minmax(0, 1fr);
    height: calc(100vh / var(--scale, 1)); /* zoom shrinks vh; undo it */
  }
  .app.wide { grid-template-columns: var(--side) minmax(0, 1fr); }
  /* Table layout: the list spans the width above the message. */
  .app.table:not(.wide) { grid-template-columns: var(--side) minmax(0, 1fr); grid-template-rows: auto minmax(0, 1fr); }
  .app.table:not(.wide) .side { grid-row: span 2; }
  .app.table:not(.wide) .list {
    height: var(--list-h, calc(42vh / var(--scale, 1))); max-height: calc(85vh / var(--scale, 1));
    border-right: 0; border-bottom: 1px solid var(--rule);
  }

  .side, .list { position: relative; }
  .side {
    display: flex; flex-direction: column; min-height: 0;
    padding: 16px 8px 8px; border-right: 1px solid var(--rule);
  }
  .scroll { flex: 1; overflow-y: auto; min-height: 0; }
  .branch { display: flex; align-items: center; position: relative; }
  .branch.tree { padding-left: calc(18px + var(--depth) * 12px); }
  .branch.tree:has(.twisty) { padding-left: calc(24px + var(--depth) * 12px); }
  .branch.tree:has(.twisty) .row { padding-left: 4px; }
  .twisty { flex: none; width: 24px; min-height: 24px; padding: 0; margin-left: -24px; color: var(--muted); font-size: 15px; line-height: 1; transform: rotate(90deg); }
  .twisty.shut { transform: none; }
  .gap { height: 12px; }
  .labels-head { display: flex; align-items: center; justify-content: space-between; padding: 14px 4px 2px 10px; }
  .labels-head button { min-width: 24px; min-height: 24px; padding: 0; color: var(--muted); font-size: 16px; line-height: 1.2; }
  .menu {
    position: fixed; z-index: 15; display: flex; flex-direction: column; min-width: 180px; padding: 4px 0;
    background: var(--paper); border: 1px solid var(--rule); border-radius: 6px;
    box-shadow: 0 8px 24px color-mix(in srgb, var(--ink) 16%, transparent);
  }
  .menu button { text-align: left; border-radius: 0; padding: 5px 14px; }
  .row {
    display: flex; justify-content: space-between; gap: 8px; width: 100%; min-width: 0;
    text-align: left; padding: var(--nav-py) 10px;
  }
  .row span:first-child { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .row.on { background: var(--paper); }
  .row.sender { content-visibility: auto; contain-intrinsic-size: auto 28px; }
  .row.virtual { color: var(--muted); }
  /* The ⋯ takes the count's place, so counts line up down the sidebar. */
  .more { position: absolute; right: 4px; min-width: 24px; min-height: 24px; padding: 0; color: var(--muted); opacity: 0; }
  .branch:hover .more, .more:focus-visible { opacity: 1; }
  .branch.tree:hover .n, .branch.tree:has(.more:focus-visible) .n { visibility: hidden; }
  .row.drop { background: var(--drop); box-shadow: inset 0 0 0 1px var(--focus); }
  .n { color: var(--muted); font-variant-numeric: tabular-nums; }
  .senders-head { display: flex; align-items: center; gap: 8px; padding: 20px 10px 6px; }
  .senders-head input { flex: 1; min-width: 0; padding: 2px 6px; }
  .foot { border-top: 1px solid var(--rule); padding-top: 8px; }
  .sync { display: flex; align-items: center; justify-content: space-between; gap: 6px; padding: 6px 10px 0; font-size: 12px; }
  .sync span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .sync button { flex: none; font-size: 12px; }
  .sync .warn { color: var(--warn); }

  .list { display: flex; flex-direction: column; min-height: 0; border-right: 1px solid var(--rule); }
  .scope { display: flex; align-items: center; gap: 6px; padding: 4px var(--row-px) 4px 12px; border-bottom: 1px solid var(--rule); font-size: 12px; min-width: 0; }
  .scope button { padding: 1px 8px; border-radius: 10px; background: var(--chrome); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0; }
  .scope .n { margin-left: auto; }
  .tools { display: flex; gap: 8px; padding: var(--tools-p); border-bottom: 1px solid var(--rule); }
  .tools input { flex: 1; min-width: 0; }
  .layout { display: flex; flex: none; border: 1px solid var(--rule); border-radius: 4px; background: var(--paper); }
  .layout button { display: grid; place-items: center; padding: 0 6px; border-radius: 0; color: var(--muted); }
  .layout button.on, .threads.on { background: var(--picked); color: var(--focus); }
  .threads { display: grid; place-items: center; flex: none; padding: 0 6px; border: 1px solid var(--rule); border-radius: 4px; background: var(--paper); color: var(--muted); }
  .presets { display: flex; flex-direction: column; margin: 0 -8px; }
  .presets button { display: flex; justify-content: space-between; gap: 16px; text-align: left; }
  .pick-time { display: flex; flex-direction: column; gap: 4px; }
  .hint { font-size: 12px; }

  .main { overflow-y: auto; min-height: 0; min-width: 0; scrollbar-gutter: stable; container-type: size; } /* fixed width while a message is measured */
  .main:focus-visible { outline: none; }
  .empty { padding: 32px 24px; }
  .bulk { max-width: 820px; margin: var(--sheet-m) auto; padding: var(--head-p); display: flex; flex-direction: column; gap: 12px; align-items: flex-start; }
  .bulk h1 { font: 500 var(--h1-size)/1.15 var(--serif); margin: 0; }
  .bulk .actions { display: flex; flex-wrap: wrap; gap: 6px; }
  .bulk .actions button { border: 1px solid var(--rule); }

  /* The one bold moment: a small ink chip carries the dragged messages. */
  .dragchip {
    position: fixed; top: -100px; left: 0; max-width: 280px; padding: 4px 10px; border-radius: 4px;
    background: var(--ink); color: var(--paper); font-size: 13px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
  }

  .toasts {
    position: fixed; bottom: 16px; left: 50%; transform: translateX(-50%); z-index: 20;
    display: flex; flex-direction: column; align-items: center; gap: 8px; width: max-content; max-width: 70vw; pointer-events: none;
  }
  .toast {
    display: flex; gap: 12px; align-items: center; pointer-events: auto;
    background: var(--ink); color: var(--paper); padding: 8px 14px; border-radius: 6px;
  }
  .toast span { overflow: hidden; display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; line-clamp: 3; }
  .toast button { flex: none; }
  .toast button { color: var(--paper); text-decoration: underline; }
  .toast button:hover { background: transparent; }
  .toast.error { box-shadow: inset 4px 0 #d93025; padding-left: 18px; } /* the toast inverts the theme, so --warn would be wrong */

  dialog {
    padding: 0; border: 1px solid var(--rule); border-radius: 6px; background: var(--paper); color: var(--ink);
    box-shadow: 0 12px 32px color-mix(in srgb, var(--ink) 18%, transparent);
  }
  dialog::backdrop { background: color-mix(in srgb, var(--ink) 12%, transparent); }
  .ask { width: min(420px, calc(100vw - 32px)); }
  .ask form { display: flex; flex-direction: column; gap: 12px; padding: 20px; }
  .ask p { margin: 0; }
  .buttons { display: flex; justify-content: flex-end; gap: 8px; }
  .buttons button { border: 1px solid var(--rule); }
  .buttons .primary { background: var(--ink); color: var(--paper); border-color: var(--ink); }
  .help { max-height: calc(85vh / var(--scale, 1)); }
  .help > div { padding: 20px 24px; }
  .help h2 { font: 500 22px/1.2 var(--serif); margin: 0 0 12px; }
  .help table { border-collapse: collapse; }
  .help td { padding: 3px 0; vertical-align: top; }
  .help td:first-child { padding-right: 24px; white-space: nowrap; }
  .help p { margin: 12px 0 0; max-width: 46ch; font-size: 13px; }
  kbd { font: inherit; font-weight: 600; }
  @media (forced-colors: active) {
    .row.on, .layout button.on, .threads.on { outline: 2px solid Highlight; outline-offset: -2px; }
  }
</style>
