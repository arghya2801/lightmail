# Changelog

## 1.3.0

- Sync only the Inbox at launch, and any other folder when you open it. Folder syncs reuse an open connection and need fewer requests.
- Fix "use of closed network connection" when you archive or delete after Lightmail has been idle (#40).
- Download the messages on screen in the background, so they open without a wait.
- Speed up conversations, folder counts, syncing and large newsletters in big mailboxes.
- Return to the same message and scroll position when you switch back to a folder, and undo more than one action with `z`.
- Add `Ctrl+,` for Settings and show the version number there.
- Improve keyboard and screen reader use, high contrast mode, and layouts in small windows.
- Offer Try again when a message fails to download, and resume a first sync that was cut off.
- Open one window per profile, and show an error message if Lightmail can't start.
- Show damaged or badly encoded messages that used to fail, and strip hidden characters from attachment names.

## 1.2.0

- Add a Sort control to set, reorder, and reverse sort levels. Paging keeps the same order as the first page.
- Keep Gmail account caches separate and verify mailbox identifiers before applying actions. Preserve confirmed changes and snoozes if a bulk operation partly fails.
- Queue Inbox refreshes during sync and fetch flag changes incrementally on servers that support it.
- Check DKIM signatures before sending one-click unsubscribe requests. Keep the manual unsubscribe link available when verification fails.
- Stream selected attachments from cached mail and save email exports without overwriting an earlier export.
- Reduce repeated message parsing, database work, and image downloads.
