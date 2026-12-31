# Lightmail audit

- [x] Confirm repository, branch, and worktree
- [x] Map entry points, build configuration, and tests
- [x] Trace mail sync, actions, database, export, and UI
- [x] Run the offline Go suite, race detector, frontend tests, vet, and an in-memory production build
- [x] Check SQLite query plans and time representative queries with 50,000 synthetic messages
- [x] Verify SQLite row ID reuse can merge unrelated conversations
- [x] Verify and rank findings

# Lightmail audit fixes

- [x] Create and verify the separate audit-fixes worktree
- [x] Isolate accounts and validate UID generations before remote actions
- [x] Preserve confirmed bulk results and snooze progress, and batch flags and Undo
- [x] Queue Inbox notifications and isolate malformed attachment metadata
- [x] Make exports collision-safe and fail closed on unsafe HTML
- [x] Fix cache ID reuse, stable cursor paging, settings persistence, and list request races
- [x] Bound image prefetch and caching, reuse parsed bodies, and reduce repeated SQL and IMAP work
- [x] Add CONDSTORE flag deltas with committed checkpoints, UID expunge checks, and full-sync fallback
- [x] Verify DKIM coverage of both unsubscribe headers before sending a one-click request
- [x] Stream selected attachments from cached MIME and write files through a temporary sibling
- [x] Run Go tests, race detector, vet, frontend tests, the production build, and the diff check
- [x] Build the MSI and verify that its executable matches the built file
- [x] Verify startup creates a cache and starts WebView2 with an isolated portable profile
- [x] Compare font subsets and GPU startup in isolated builds. Keep current font coverage and GPU default.
- [ ] Verify rendered WebView2 interactions. The hidden process started, but the local debugging endpoint did not open.
- [ ] Verify against a live Gmail test mailbox using read-only commands
- [ ] Adopt Gmail-native message IDs. Awaiting a decision about patching the pinned IMAP client.
- [ ] Add measured list virtualization. Awaiting a decision about coordinating list rendering and keyboard navigation.

Font assets total 298,876 bytes. Latin-only assets would total 158,832 bytes and drop dedicated Latin Extended and Vietnamese coverage.
Four isolated starts measured 166.1–167.3 MiB private memory with GPU off and 223.8–224.2 MiB with GPU on. WebView2 process detection was 779–821 ms off and 494–502 ms on. These checks did not measure reader scrolling.

## GitHub release

- [x] Verify current published release v1.1.0
- [x] Run local Go and frontend checks
- [x] Commit and push audit-fixes and open PR #39
- [x] Verify GitHub checks and merge PR #39
- [x] Confirm v1.2.0, update the version and changelog, and push the release tag
- [x] Verify installer and portable assets and publish v1.2.0

# UX pass, then bugs and performance

Base: v1.2.0 (origin/main), detached worktree, nothing committed.

- [x] Baseline: Go tests, vet, gofmt, frontend tests and build
- [x] Harness: real frontend, synthetic mail, headless Chrome
- [x] Four UX raters score usability, UI and UX out of 10
- [x] Merge their findings and apply them
- [x] Re-rate the changed UI (two raters who hadn't seen it; their findings applied, not rated again)
- [x] Ten agents look for bugs and bottlenecks (two were cut off; finished from their files)
- [x] Verify each finding, fix the real ones
- [x] Measure before and after
- [x] Final checks: Go tests, race, vet, gofmt, frontend tests, build
- [x] Issue #40: reconnect when Gmail closed the connection, or after a minute unused
- [x] Download mail before it's opened: newest 200 in the Inbox, and what's on screen
- [x] Sync only the Inbox at launch, and a folder when it's opened, with fewer round trips
- [ ] Try the real app: single window, startup error box, save dialog, a real Gmail sync

Found, not fixed:

- [ ] A message with big attachments still downloads whole before its text shows
- [ ] Two messages with the same Message-ID in one folder count as one, and both can vanish; needs a cache migration
- [ ] A read/star change on a message whose UID went stale is dropped silently
- [ ] Lists load every row; past about 3,000 loaded rows, actions slow to 70 ms or more
- [ ] Chinese and Japanese text only matches from the start of a phrase in search
- [ ] cache.db never shrinks after mail is removed
- [ ] Forwarded mail attached as message/rfc822 is listed as just "attachment"
