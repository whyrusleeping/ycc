---
id: "0677"
title: 'iOS: send a file to a project'
status: done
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

## Acceptance criteria

- A file of more than 32 MiB picked on iOS arrives byte-identical in the project's upload directory, and the app shows its path.
- Interrupting the network mid-upload and restoring it completes the upload without restarting from zero.
- docs/design/ios-client.md describes the flow.

## Outcome

"Send file to project…" is now in the iOS project overflow menu and the session action menu. It opens the system document picker and uploads through 0676's chunked RPCs. - YccKit `FileUploadModel` opens the file through a file coordinator, hashes it with SHA-256 (the daemon verifies it), and sends chunks of at most 4 MiB. - After a connection drop it backs off and resumes from GetUpload's offset. Retry resumes a failed upload. A finish whose response was lost is only reconciled, ending in an "unconfirmed" state rather than a duplicate upload. Cancel discards the daemon's partial and is not offered once FinishUpload has been sent. - A sheet shows progress, Cancel, Retry, and the finished path with Copy. From a session, the path is appended to the composer (absolute for a workstream worktree). - docs/design/ios-client.md describes the flow. The share extension is split out as proposed 0678. - Verified on the Mac sim ycc-0677 against a scratch daemon: a 41.9 MB file arrived byte-identical. A 69.2 MB upload had its network cut at 16 MiB, then resumed from 16 MiB without restarting and arrived byte-identical. Session mention and cancel cleanup also checked. YccKit tests: 844 pass. xcodebuild has no warnings. Sol accepted in round 5.

Commit: iOS: send a file to a project, with resumable chunked upload, progress, cancel, and the path mentioned in the session composer (0677)
