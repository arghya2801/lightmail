<script>
  import { onDestroy } from 'svelte'
  import { hour12 } from './MailList.svelte'
  import { OpenLink } from '../wailsjs/go/main/App'

  // actions: [{ label, key, run }] for this message, built by App so the bulk panel shares them.
  // thread is msg's conversation, oldest first; onthread opens one of its messages.
  let { msg, actions, chips, onkey, zoom, onzoom, onsave, onattach, onimages, onerror, onretry, thread, onthread, onunsubscribe } = $props()
  const short = (s) => new Date(s * 1000).toLocaleString('en-GB', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', hour12 })
  const brief = (addresses) => addresses.slice(0, 2).join(', ') + (addresses.length > 2 ? ` +${addresses.length - 2}` : '')

  const kb = (n) => (n < 1024 * 1024 ? Math.max(1, Math.round(n / 1024)) + ' KB' : (n / 1024 / 1024).toFixed(1) + ' MB')

  let frame = $state()

  // Mail is designed for white; keep that whatever the app theme.
  const inject = `<style>html{background:#fff;overflow:hidden}</style>`
  const srcdoc = $derived(msg.html.includes('</head>') ? msg.html.replace('</head>', inject + '</head>') : inject + msg.html)

  const date = $derived(new Date(msg.date * 1000).toLocaleString('en-GB', { weekday: 'long', day: 'numeric', month: 'long', year: 'numeric', hour: '2-digit', minute: '2-digit', hour12 }))

  // Size the frame to its content so the pane scrolls, not the frame. Zoom is applied
  // inside the frame; fixed-width mail zoomed past the pane widens it instead of clipping.
  // Measures from zero (scrollHeight never reports less than the frame) and keeps the reading spot.
  // settled is the body size fit left behind: a resize back to it is fit's own doing, and
  // refitting on it loops forever on mail whose layout depends on the pane's scrollbar.
  let settled = ''
  let observer
  let fitFrame
  onDestroy(() => { observer?.disconnect(); cancelAnimationFrame(fitFrame) })
  function scheduleFit() {
    cancelAnimationFrame(fitFrame)
    fitFrame = requestAnimationFrame(fit)
  }
  const size = (b) => `${b.offsetWidth}x${b.offsetHeight}`
  function fit() {
    const el = frame?.contentDocument?.documentElement
    if (!el) return
    const pane = frame.closest('.main')
    const top = pane ? frame.getBoundingClientRect().top - pane.getBoundingClientRect().top + pane.scrollTop : 0
    const read = pane ? pane.scrollTop - top : 0
    const before = frame.offsetHeight
    el.style.zoom = zoom / 100
    frame.style.minWidth = frame.style.height = '0'
    frame.style.minWidth = el.scrollWidth > el.clientWidth ? el.scrollWidth + 'px' : ''
    frame.style.height = el.scrollHeight + 'px'
    if (pane && read > 0 && before) pane.scrollTop = top + (read * frame.offsetHeight) / before
    if (frame.contentDocument.body) settled = size(frame.contentDocument.body)
  }
  $effect(() => {
    zoom
    fit()
  })

  // Ctrl+wheel zooms the message; pixel deltas (touchpads) add up to one step per notch.
  let wheelSum = 0
  function onwheel(e) {
    if (!e.ctrlKey) return
    e.preventDefault()
    wheelSum += e.deltaY
    if (Math.abs(wheelSum) >= 50) {
      onzoom(wheelSum < 0 ? 1 : -1)
      wheelSum = 0
    }
  }

  function loaded() {
    const doc = frame.contentDocument
    fit()
    observer?.disconnect()
    cancelAnimationFrame(fitFrame)
    observer = new ResizeObserver(() => size(doc.body) !== settled && scheduleFit())
    observer.observe(doc.body)
    doc.addEventListener('wheel', onwheel, { passive: false })
    doc.addEventListener('click', (e) => {
      const a = e.target.closest?.('a, area')
      if (a) {
        e.preventDefault()
        const href = (a.getAttribute('href') ?? a.getAttribute('xlink:href') ?? '').trim()
        if (href.startsWith('#')) {
          try { doc.getElementById(decodeURIComponent(href.slice(1)))?.scrollIntoView() } catch {}
          return
        }
        if (!href) return
        try {
          const raw = href.startsWith('//') ? 'https:' + href : /^www\./i.test(href) ? 'https://' + href : href
          const url = new URL(raw, doc.baseURI)
          OpenLink(url.href).catch((err) => onerror("Couldn't open the link. " + err))
        } catch (err) { onerror("Couldn't open the link. " + err) }
      }
    })
    doc.addEventListener('keydown', onkey)
  }
</script>

<article class="sheet">
  <header>
    <h1>{msg.subject || '(no subject)'}</h1>
    <p class="by muted">
      <span class="who">{msg.fromName || msg.fromAddr}</span>{#if msg.fromAddr && msg.fromName !== msg.fromAddr}&ensp;&lt;{msg.fromAddr}&gt;{/if}, {date}
      {#if msg.unsubscribe}<button class="unsub" onclick={onunsubscribe}
          title={msg.oneClick ? 'Ask the sender to stop sending this mail' : `Open ${msg.unsubscribe.startsWith('mailto:') ? 'an unsubscribe email' : 'the unsubscribe page'}`}>Unsubscribe</button>{/if}
    </p>
    {#if msg.toAddrs?.length || msg.ccAddrs?.length}
      <details class="recipients">
        <summary title={[msg.toAddrs?.length ? 'To: ' + msg.toAddrs.join(', ') : '', msg.ccAddrs?.length ? 'Cc: ' + msg.ccAddrs.join(', ') : ''].filter(Boolean).join('\n')}>
          {#if msg.toAddrs?.length}to {brief(msg.toAddrs)}{/if}{#if msg.ccAddrs?.length}{msg.toAddrs?.length ? ', ' : ''}cc {brief(msg.ccAddrs)}{/if}
        </summary>
        {#if msg.toAddrs?.length}<p>To: {msg.toAddrs.join(', ')}</p>{/if}
        {#if msg.ccAddrs?.length}<p>Cc: {msg.ccAddrs.join(', ')}</p>{/if}
      </details>
    {:else if msg.to}<p class="muted recipients">to {msg.to}</p>{/if}
    {#if chips.length || msg.attachments?.length}
      <!-- Capped, so many labels or attachments can't fill the pinned header. -->
      <div class="extra">
        {#if chips.length}
          <p class="chips">{#each chips as c}<span class="chip">{c}</span>{/each}</p>
        {/if}
        {#if msg.attachments?.length}
          <ul class="files" aria-label="Attachments">
            {#each msg.attachments as f, i}
              <li>
                <span class="name" title={f.name}>{f.name} <span class="muted">{kb(f.size)}</span></span>
                {#if f.open}<button onclick={() => onattach(i, true)} title="Open {f.name}">Open</button>{/if}
                <button onclick={() => onattach(i, false)} title="Save {f.name}">Save</button>
              </li>
            {/each}
          </ul>
        {/if}
      </div>
    {/if}
    <div class="actions">
      {#each actions as a (a.key || a.label)}<button onclick={a.run} title={a.key ? `${a.label} (${a.key})` : a.label}>{a.label}</button>{/each}
      <button onclick={onsave} disabled={!!msg.error || msg.loading} title="Save as HTML (Shift+S)" aria-label="Save as HTML">Save</button>
      {#if zoom !== 100}<button class="muted zoom" onclick={() => onzoom(0)} title="Reset zoom (Ctrl+0)">{zoom}%</button>{/if}
    </div>
  </header>

  {#if thread?.length > 1}
    <nav class="thread" aria-label="Conversation, {thread.length} messages">
      {#each thread as t (t.id)}
        <button class:on={t.id === msg.id} class:unread={!t.read} aria-current={t.id === msg.id ? 'true' : undefined} onclick={() => t.id !== msg.id && onthread(t)}>
          <span class="who">{t.fromName || t.fromAddr}</span><span class="muted">{short(t.date)}</span>
        </button>
      {/each}
    </nav>
  {/if}
  {#if msg.blocked}
    <p class="blocked">
      <span class="muted" title="Remote images can tell the sender when you opened a message.">Remote images are hidden.</span>
      <button onclick={() => onimages(false)}>Load images</button>
      <button onclick={() => onimages(true)}>Always for {msg.fromAddr}</button>
    </p>
  {/if}
  <div class="body" {onwheel}>
    {#if msg.error}
      <p class="error">{msg.error} <button onclick={onretry}>Try again</button></p>
    {:else if msg.loading}
      <p class="error loading">Downloading the message…</p>
    {:else}
      <iframe bind:this={frame} title={msg.subject} sandbox="allow-same-origin" {srcdoc} onload={loaded}></iframe>
    {/if}
  </div>
</article>

<style>
  .sheet {
    max-width: 820px; margin: var(--sheet-m) auto 64px; width: calc(100% - 2 * var(--sheet-m)); background: var(--paper);
    border: 1px solid var(--rule); border-radius: 3px;
  }
  /* Pinned while the message scrolls under it. */
  header { padding: var(--head-p); position: sticky; top: 0; z-index: 1; background: var(--paper); border-radius: 3px 3px 0 0; }
  h1 {
    font: 500 var(--h1-size)/1.15 var(--serif); font-optical-sizing: auto; letter-spacing: -0.01em;
    margin: 0 0 10px; text-wrap: balance;
  }
  .by { margin: 0 0 6px; }
  .recipients { margin: 0 0 10px; color: var(--muted); font-size: 13px; overflow-wrap: anywhere; max-height: 20vh; overflow-y: auto; }
  .recipients summary { cursor: pointer; }
  .recipients p { margin: 4px 0; }
  .who { color: var(--ink); }
  .chips { display: flex; flex-wrap: wrap; gap: 4px; margin: 0 0 12px; }
  .files { list-style: none; display: flex; flex-wrap: wrap; gap: 6px; margin: 0 0 12px; padding: 0; }
  .extra { max-height: calc(30vh / var(--scale, 1)); overflow-y: auto; margin: 0 0 12px; }
  .extra > :last-child { margin-bottom: 0; }
  .files li { display: flex; border: 1px solid var(--rule); border-radius: 3px; min-width: 0; }
  .files .name { padding: 3px 10px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 32ch; }
  .files button { border-left: 1px solid var(--rule); border-radius: 0; padding: 3px 10px; }
  .files .muted { font-size: 12px; margin-left: 4px; }
  .chip { font-size: 12px; padding: 1px 8px; border-radius: 10px; background: var(--chrome); color: var(--muted); }
  .actions { display: flex; flex-wrap: wrap; gap: 3px; align-items: center; }
  .actions button { padding: 3px 6px; font-size: 13px; white-space: nowrap; border: 1px solid var(--rule); }
  .actions button:disabled { opacity: 0.5; cursor: default; }
  .zoom { font-size: 12px; font-variant-numeric: tabular-nums; }
  .body { position: relative; }
  .unsub { margin-left: 8px; padding: 0 4px; font-size: 12px; color: inherit; text-decoration: underline; }
  .thread { display: flex; flex-direction: column; max-height: calc(24vh / var(--scale, 1)); overflow-y: auto; padding: 4px 32px; border-top: 1px solid var(--rule); font-size: 13px; }
  .thread button { display: flex; justify-content: space-between; gap: 12px; text-align: left; padding: 2px 8px; }
  .thread .who { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .thread .muted { flex: none; font-variant-numeric: tabular-nums; }
  .thread .unread .who { font-weight: 600; }
  .thread .on { background: var(--picked); }
  .blocked {
    display: flex; flex-wrap: wrap; align-items: center; gap: 4px 8px; margin: 0; padding: 8px 40px;
    border-top: 1px solid var(--rule); font-size: 13px;
  }
  .blocked .muted { margin-right: auto; }
  .blocked button, .error button { border: 1px solid var(--rule); }
  .error { margin: 0; padding: 16px 40px 24px; border-top: 1px solid var(--rule); color: var(--muted); }
  /* In a small pane the pinned header would hide the message, so it scrolls away instead. */
  @container (max-height: 620px) or (max-width: 420px) {
    header { position: static; }
  }
  @container (max-height: 400px) {
    .sheet { margin-top: 8px; }
    header { padding: 12px 24px 10px; }
    h1 { font-size: 20px; margin-bottom: 4px; }
    .by, .recipients, .extra { margin-bottom: 4px; }
    .thread { max-height: 56px; padding: 4px 16px; }
  }
  @container (max-width: 420px) {
    header { padding: 16px 20px 12px; }
    h1 { font-size: 22px; }
    .files li { width: 100%; }
    .files .name { flex: 1; max-width: none; }
    .thread { padding: 4px 12px; }
    .blocked, .error { padding-left: 20px; padding-right: 20px; }
  }
  @media (forced-colors: active) {
    .thread .on { outline: 2px solid Highlight; outline-offset: -2px; }
  }
  /* Only says so when the download is slow; a cached body arrives before this shows. */
  .loading { opacity: 0; animation: show 0s 400ms forwards; }
  @keyframes show { to { opacity: 1; } }
  /* Mail is shown on white, so it must see a light theme too: inside the frame,
     prefers-color-scheme follows this color-scheme. Dark-mode rules in mail
     (white links, say) would otherwise land on white. */
  iframe { display: block; width: 100%; height: 150px; border: 0; border-top: 1px solid var(--rule); background: #fff; color-scheme: light; }
</style>
