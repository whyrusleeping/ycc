---
id: "0678"
title: 'iOS: "Share → ycc" extension that sends a file to a project'
status: proposed
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on:
    - "0677"
spec_refs:
    - docs/design/ios-client.md
---

## Description
Split from 0677 (iOS send-file flow), whose scope named a share-sheet entry as desirable and to be left as a proposed follow-up if it proved too large. 0677 sends files only from the app's own menus ("Send file to project…").

## Why
To send a file from Files, Mail or Safari today, the user has to open ycc, then pick the file again in the document picker. A share extension would let them send it straight from the share sheet.

## Scope
- A share extension target that accepts any file, picks a project (and optionally a session), and uploads it with YccKit's `FileUploadModel` over the chunked upload RPCs.
- Shared credentials: the active connection and token through a keychain access group / app group, never copied into extension-readable plain storage.
- A share extension has little memory and runtime, so a large file needs either a background `URLSession` upload (the Connect client cannot do this today) or a handoff to the app (copy into the app group and open the app to finish).

## Acceptance criteria
- Sharing a file of more than 32 MiB from the Files app to ycc lands it byte-identical in the chosen project's `.ycc/uploads`, with the path shown.
- The token is never written outside the keychain.
- Built and checked on the configured Mac (xcodebuild plus a simulator screenshot of the share flow).

## Work log
