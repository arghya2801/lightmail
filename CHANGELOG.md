# Changelog

## 1.2.0

- Add a Sort control to set, reorder, and reverse sort levels. Paging keeps the same order as the first page.
- Keep Gmail account caches separate and verify mailbox identifiers before applying actions. Preserve confirmed changes and snoozes if a bulk operation partly fails.
- Queue Inbox refreshes during sync and fetch flag changes incrementally on servers that support it.
- Check DKIM signatures before sending one-click unsubscribe requests. Keep the manual unsubscribe link available when verification fails.
- Stream selected attachments from cached mail and save email exports without overwriting an earlier export.
- Reduce repeated message parsing, database work, and image downloads.
