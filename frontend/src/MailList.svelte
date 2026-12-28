<script module>
  // 12 or 24 hours, as Windows is set, wherever a time shows beside en-GB dates.
  export const { hour12 } = new Intl.DateTimeFormat([], { hour: 'numeric' }).resolvedOptions()
</script>

<script>
  import { resize } from './resize.js'
  import { adjacentMessage } from './selection.js'

  // selected is a SvelteSet of ids owned by App; current is the open message's id.
  // sort is "col:dir,..." in priority order. The headings set it: click sorts by that
  // column alone (again flips it), Shift+click adds it as the next level, then flips, then drops it.
  // table lines the headings up as columns over the rows.
  let { items, selected, current, onpick, onopen, ontoggle, onstar, ondragstart, onmore, onscrolled, el = $bindable(), empty, table, sort, onsort } = $props()
  let focused = $state(null)
  let picks = $derived(new Set(selected)) // a plain Set, so 5,000 rows don't each watch the reactive one
  let focusId = $derived(items.some((m) => m.id === focused) ? focused : items.some((m) => m.id === current) ? current : items[0]?.id)

  function rowkey(e, m) {
    const row = e.currentTarget
    if (['ArrowUp', 'ArrowDown', 'Home', 'End'].includes(e.key)) {
      e.preventDefault()
      e.stopPropagation()
      const next = adjacentMessage(items, m.id, e.key)
      if (!next) return
      focused = next.id
      if (e.shiftKey) {
        if (!selected.size) ontoggle(m)
        onpick(next, e)
      }
      const target = el.querySelector(`[data-id="${next.id}"]`)
      target?.focus()
      target?.scrollIntoView({ block: 'nearest' })
      if (next === items.at(-1)) onmore()
    } else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
      e.preventDefault()
      e.stopPropagation()
      const stops = [row, ...row.querySelectorAll('input, button')]
      stops[Math.max(0, Math.min(stops.length - 1, stops.indexOf(e.target) + (e.key === 'ArrowRight' ? 1 : -1)))].focus()
    } else if (e.target === row && (e.key === 'Enter' || (e.key === ' ' && (m.id !== current || selected.size)))) { // on the open message, Space pages through it
      e.preventDefault()
      e.stopPropagation()
      e.key === 'Enter' ? onopen(m) : ontoggle(m, e)
    }
  }

  // Built once: making a formatter costs more than the row it formats.
  const timeFmt = new Intl.DateTimeFormat([], { hour: '2-digit', minute: '2-digit' })
  const dayFmt = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short' })
  const yearFmt = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short', year: 'numeric' })
  const fullFmt = new Intl.DateTimeFormat('en-GB', { dateStyle: 'full', timeStyle: 'short', hour12 })
  const year = new Date().getFullYear()
  const fmtDate = (s) => {
    const d = new Date(s * 1000)
    if (d.toDateString() === new Date().toDateString()) return timeFmt.format(d)
    return (d.getFullYear() === year ? dayFmt : yearFmt).format(d)
  }

  const spoken = (m) => [m.read ? 'Read' : 'Unread', m.flagged && 'starred', m.fromName || m.fromAddr, m.subject || '(no subject)', fmtDate(m.date),
    m.count > 1 && `${m.count} messages`, m.hasAttachment && 'has attachments'].filter(Boolean).join(', ')

  const firstDir = { date: 'desc', unread: 'desc', star: 'desc', sender: 'asc', subject: 'asc' }
  let keys = $derived.by(() => {
    const seen = new Set()
    const result = (typeof sort === 'string' ? sort : '').split(',').map((t) => t.split(':')).filter(([col]) => {
      if (!Object.hasOwn(firstDir, col) || seen.has(col)) return false
      seen.add(col)
      return true
    }).map(([col, dir]) => [col, dir === 'desc' ? 'desc' : 'asc'])
    return result.length ? result : [['date', 'desc']]
  })
  function sortBy(col, e) {
    const i = keys.findIndex(([c]) => c === col)
    const flip = (d) => (d === 'asc' ? 'desc' : 'asc')
    let next
    if (!e.shiftKey) next = [[col, i === 0 && keys.length === 1 ? flip(keys[0][1]) : firstDir[col]]]
    else if (i < 0) next = [...keys, [col, firstDir[col]]]
    else if (keys[i][1] === firstDir[col]) next = keys.map((k, j) => (j === i ? [col, flip(k[1])] : k))
    else next = keys.filter((_, j) => j !== i)
    updateSort(next)
  }
  function sortKeys(node) {
    function onkey(e) {
      if (e.key === 'Escape') { node.open = false; node.querySelector('summary').focus() }
      if (!e.ctrlKey && !e.metaKey && !e.altKey) e.stopPropagation()
    }
    const outside = (e) => { if (e.target instanceof Node && !node.contains(e.target)) node.open = false }
    node.addEventListener('keydown', onkey)
    addEventListener('pointerdown', outside)
    addEventListener('focusin', outside)
    return { destroy: () => { removeEventListener('pointerdown', outside); removeEventListener('focusin', outside) } }
  }
  function updateSort(next) {
    onsort(next.length ? next.map((k) => k.join(':')).join(',') : 'date:desc')
  }
  function moveSort(i, step) {
    const next = keys.map((k) => [...k])
    const j = i + step
    ;[next[i], next[j]] = [next[j], next[i]]
    updateSort(next)
  }
  const cols = { unread: 'Unread', star: 'Starred', sender: 'Sender', subject: 'Subject', date: 'Date' }
  const dirNames = { sender: ['A to Z', 'Z to A'], subject: ['A to Z', 'Z to A'], date: ['oldest first', 'newest first'], unread: ['read first', 'unread first'], star: ['unstarred first', 'starred first'] }
  const dirName = (col, d) => dirNames[col][d === 'desc' ? 1 : 0]
  const full = (s) => fullFmt.format(s * 1000)

  function onscroll(e) {
    const t = e.currentTarget
    onscrolled()
    if (t.scrollTop + t.clientHeight > t.scrollHeight - 400) onmore()
  }
</script>

{#snippet heading(col, text)}
  {@const i = keys.findIndex(([c]) => c === col)}
  <button class:on={i >= 0} onclick={(e) => sortBy(col, e)}
    title="Sort by {cols[col]}. Shift+click adds it as another level; again reverses it, a third time removes it."
    aria-label="Sort by {cols[col]}{i >= 0 ? `, sorted ${dirName(col, keys[i][1])}${keys.length > 1 ? `, level ${i + 1} of ${keys.length}` : ''}` : ''}">
    {text}{#if i >= 0}{keys[i][1] === 'desc' ? ' ↓' : ' ↑'}{#if keys.length > 1}<sup>{i + 1}</sup>{/if}{/if}
  </button>
{/snippet}

<details class="sort-control" use:sortKeys>
  <summary>Sort: {keys.map(([col, dir]) => `${cols[col]}, ${dirName(col, dir)}`).join('; ')}</summary>
  <div class="sort-options">
    <p>Sort levels, in order</p>
    <ol>
      {#each keys as [col, dir], i (col)}
        <li>
          <span>{cols[col]}: {dirName(col, dir)}</span>
          <button type="button" aria-label="Move {cols[col]} up" disabled={i === 0} onclick={() => moveSort(i, -1)}>Up</button>
          <button type="button" aria-label="Move {cols[col]} down" disabled={i === keys.length - 1} onclick={() => moveSort(i, 1)}>Down</button>
          <button type="button" aria-label="Reverse {cols[col]} order" onclick={() => updateSort(keys.map((k, j) => j === i ? [col, dir === 'asc' ? 'desc' : 'asc'] : k))}>Reverse</button>
          <button type="button" aria-label="Remove {cols[col]} sort level" disabled={keys.length === 1} onclick={() => updateSort(keys.filter((_, j) => j !== i))}>Remove</button>
        </li>
      {/each}
    </ol>
    {#if keys.length < Object.keys(cols).length}
      <label>Add level
        <select aria-label="Add sort level" value="" onchange={(e) => { const col = e.currentTarget.value; if (col) updateSort([...keys, [col, firstDir[col]]]); e.currentTarget.value = '' }}>
          <option value="">Choose a field</option>
          {#each Object.entries(cols).filter(([col]) => !keys.some(([key]) => key === col)) as [col, name]}
            <option value={col}>{name}</option>
          {/each}
        </select>
      </label>
    {/if}
  </div>
</details>

<div class="head" class:table>
  <div class="pick">{@render heading('unread', '●')}</div>
  <div class="star">{@render heading('star', '★')}</div>
  <div class="from">
    {@render heading('sender', 'Sender')}
    {#if table}<div class="split x" use:resize={{ name: '--col-from', min: 80, max: 600, label: 'Resize the Sender column' }}></div>{/if}
  </div>
  <div class="subj">{@render heading('subject', 'Subject')}</div>
  <div class="date">
    {#if table}<div class="split x" use:resize={{ name: '--col-date', min: 56, max: 240, invert: true, label: 'Resize the Date column' }}></div>{/if}
    {@render heading('date', 'Date')}
  </div>
</div>

<div class="items" class:table class:selecting={selected.size > 0} bind:this={el} {onscroll} role="grid" aria-multiselectable="true" aria-label="Messages" aria-colcount="5">
  {#each items as m (m.id)}
    {@const picked = picks.has(m.id)}
    <div class="item" class:unread={!m.read} class:open={current === m.id} class:picked
      data-id={m.id} role="row" aria-selected={picked} aria-current={current === m.id ? 'true' : undefined}
      aria-label={spoken(m)}
      tabindex={focusId === m.id ? 0 : -1} draggable="true"
      onfocusin={() => (focused = m.id)} onclick={(e) => onpick(m, e)} ondblclick={(e) => { if (!e.target.closest('input, button')) onopen(m) }} onkeydown={(e) => rowkey(e, m)} ondragstart={(e) => ondragstart(e, m)}>
      <!-- svelte-ignore a11y_click_events_have_key_events -->
      <span role="gridcell" tabindex="-1" class="pick" onclick={(e) => { e.stopPropagation(); ontoggle(m, e) }}><input type="checkbox" tabindex="-1" checked={picked} aria-label="Select {m.subject || 'message'}"
        onclick={(e) => { e.stopPropagation(); ontoggle(m, e) }} /></span>
      <span role="gridcell" class="star"><button class="star-button" tabindex="-1" class:on={m.flagged} aria-label={m.flagged ? 'Unstar' : 'Star'} title="{m.flagged ? 'Unstar' : 'Star'} (s)"
        onclick={(e) => { e.stopPropagation(); onstar(m) }}>{m.flagged ? '★' : '☆'}</button></span>
      <span role="gridcell" class="from" title={m.fromAddr}>{m.fromName || m.fromAddr || '(unknown sender)'}{#if m.count > 1}<span class="count" aria-label=", {m.count} messages">&ensp;{m.count}</span>{/if}</span>
      <span role="gridcell" class="date" title={full(m.date)}>{fmtDate(m.date)}</span>
      <span role="gridcell" class="subj">{#if m.hasAttachment}<svg class="attachment" viewBox="0 0 16 16" width="13" height="13" role="img" aria-label="Has attachments"><path d="m5 9 5-5a2 2 0 0 1 3 3l-7 7a3 3 0 0 1-4-4l7-7" fill="none" stroke="currentColor" stroke-width="1.4" /></svg> {/if}{m.subject || '(no subject)'}</span>
    </div>
  {:else}
    <p class="empty muted">{@render empty()}</p>
  {/each}
</div>

<style>
  .sort-control { position: relative; padding: 4px var(--row-px); border-bottom: 1px solid var(--rule); font-size: 12px; }
  .sort-control summary { cursor: pointer; padding: 3px 0; color: var(--muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .sort-control summary:hover, .sort-control[open] summary { color: var(--ink); }
  .sort-options { position: absolute; z-index: 3; top: 100%; left: 0; width: min(460px, 100%); max-height: 60vh; overflow: auto; padding: 12px; background: var(--paper); border: 1px solid var(--rule); box-shadow: 0 4px 12px #0003; }
  .sort-options p { margin: 0 0 8px; }
  .sort-options ol { margin: 0 0 8px; padding-left: 24px; }
  .sort-options li > * { vertical-align: middle; }
  .sort-options li { margin: 4px 0; white-space: nowrap; }
  .sort-options li span { display: inline-block; width: calc(100% - 200px); overflow: hidden; text-overflow: ellipsis; }
  .sort-options button { border: 1px solid var(--rule); margin-left: 4px; padding: 2px 4px; }
  .sort-options button:disabled { opacity: 0.5; cursor: default; }
  .sort-options select { margin-left: 4px; padding: 2px; }
  .items { overflow-y: auto; flex: 1; }
  .item {
    display: grid; align-items: center; column-gap: 6px; row-gap: var(--row-gap);
    grid-template-columns: 20px 24px minmax(0, 1fr) auto;
    grid-template-areas: 'pick star from date' 'pick star subj subj';
    padding: var(--row-py) var(--row-px) var(--row-py) 6px; border-bottom: 1px solid var(--rule);
    cursor: default; user-select: none; border-left: 3px solid transparent;
    content-visibility: auto; contain-intrinsic-size: auto 60px; /* skip layout and paint for rows out of view */
  }
  /* Headings share the rows' columns. Two-line cards have no columns to head; Sort covers them. */
  :global([data-density='comfortable']) .head:not(.table) { display: none; }
  .head { grid-template-columns: 20px 24px auto minmax(0, 1fr) auto; grid-template-areas: 'pick star from subj date'; }
  :global([data-density='compact']) .item, :global([data-density='compact']) .head {
    grid-template-columns: 20px 24px minmax(0, 9em) minmax(0, 1fr) auto;
    grid-template-areas: 'pick star from subj date';
  }
  @media (max-width: 1100px) {
    :global([data-density='compact']) .item, :global([data-density='compact']) .head { grid-template-columns: 20px 24px minmax(0, 6em) minmax(0, 1fr) auto; }
  }
  /* Table: fixed columns, so rows line up under the headings. */
  .head.table, .items.table .item {
    grid-template-columns: 20px 24px var(--col-from, minmax(0, 1.2fr)) minmax(0, 3fr) var(--col-date, 7.5em);
    grid-template-areas: 'pick star from subj date';
  }
  /* Same scrollbar gutter on both, so the columns match. */
  .head, .items { scrollbar-gutter: stable; }
  .head { overflow-y: hidden; }
  .items.table .item { padding-top: calc(var(--row-py) * 0.6); padding-bottom: calc(var(--row-py) * 0.6); }
  .head {
    display: grid; column-gap: 6px; align-items: center;
    padding: 2px var(--row-px) 2px 6px; border-left: 3px solid transparent; border-bottom: 1px solid var(--rule);
    color: var(--muted); user-select: none;
  }
  /* Small text on the cells, not the row: the row's font size sets the em-based columns, which must match the rows'. */
  .head > div { position: relative; min-width: 0; overflow: visible; white-space: nowrap; font-size: 12px; }
  .head .pick, .head .star { opacity: 1; padding: 0; color: inherit; }
  .head .pick button, .head .star button { width: 100%; text-align: center; }
  .head sup { font-size: 9px; }
  .head .date .split { left: -6px; right: auto; }
  .head button { padding: 2px 0; border-radius: 0; text-align: left; color: inherit; white-space: nowrap; }
  .head button:hover { background: none; color: var(--ink); }
  .head .on { color: var(--ink); font-weight: 600; }
  .head .date, .items.table .date { text-align: right; }
  .item:hover { background: color-mix(in srgb, var(--paper) 50%, var(--chrome)); }
  .item:focus-visible { outline: 2px solid var(--focus); outline-offset: -2px; }
  .item.open { background: var(--paper); border-left-color: var(--ink); }
  .item.picked { background: var(--picked); border-left-color: var(--focus); }

  .pick { grid-area: pick; margin: 0; opacity: 0; }
  .item .pick { align-self: stretch; display: grid; place-items: center; }
  .pick input { margin: 0; width: 16px; height: 16px; }
  .item:hover .pick, .selecting .pick, .item:focus-within .pick { opacity: 1; }
  .star { grid-area: star; }
  .star-button { display: block; width: 24px; height: 24px; padding: 0; line-height: 1; color: var(--muted); opacity: 0.8; }
  .star-button:hover { background: none; opacity: 1; }
  .star-button.on { color: var(--star); opacity: 1; }

  .from, .subj { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .from { grid-area: from; color: var(--muted); }
  .date { grid-area: date; font-size: 12px; color: var(--muted); font-variant-numeric: tabular-nums; }
  .subj { grid-area: subj; color: color-mix(in srgb, var(--ink) 80%, var(--chrome)); }
  .unread .from, .unread .subj { color: var(--ink); font-weight: 600; }
  .count { color: var(--muted); font-weight: 400; font-size: 12px; font-variant-numeric: tabular-nums; }
  .empty { padding: 32px 24px; }
  @media (forced-colors: active) {
    .item { border-left-color: Canvas; }
    .item.open, .item.picked { border-left-color: Highlight; }
    .item.open { outline: 2px solid Highlight; outline-offset: -2px; }
  }
</style>
