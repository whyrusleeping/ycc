---
id: "0677"
title: 'iOS: send a file to a project'
status: todo
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on:
    - "0676"
spec_refs:
    - docs/design/ios-client.md
---

## Description
Status: todo, blocked on 0676 (daemon chunked file upload). Accepted by the user on 2026-12-11 in the same conversation as 0676. It is split from 0676 because it is verified separately on the Mac (xcodebuild plus simulator screenshots) and consumes 0676's API.

## Why
The user wants to send a large zip from their phone to a project so agents can use it. Today the iOS app can attach only pictures.

## Scope
- "Send file to project…" in the project overflow menu (and in a session's menu, which also targets that session). It opens the system document picker (`fileImporter`, any content type) and uploads via 0676's chunked API.
- A system share-sheet entry ("Share → ycc") is desirable so a file can be sent straight from Files, Mail or Safari. If a share extension proves too large (extension target, shared credentials, background upload), leave it as a proposed follow-up.
- Upload progress with cancel; resumes from the last acknowledged offset after a network drop or app backgrounding (a background URLSession if practical, otherwise resume on return to the foreground).
- On completion, show the project-relative path with a copy action. When started from a session, insert a mention of the path into the composer (or rely on 0676's optional session note) so the agent learns of the file.
- YccKit unit tests for chunking/resume logic; built and checked on the configured Mac with a simulator screenshot of the picker → progress → done flow, per the standing iOS verification preference.

## Acceptance criteria
- A file of more than 32 MiB picked on iOS arrives byte-identical in the project's upload directory, and the app shows its path.
- Interrupting the network mid-upload and restoring it completes the upload without restarting from zero.
- docs/design/ios-client.md describes the flow.

## Work log
