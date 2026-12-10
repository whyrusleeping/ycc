---
id: "0676"
title: 'Daemon: chunked file upload into a project'
status: done
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md
---

## Description
Status: done. The user accepted this on 2026-12-11 in session s_jolly-panda-86d1 ("lets add a 'send file to project' flow"). 0677 (iOS send-file flow) builds on it.

The user wants to send arbitrary files, typically a large zip, from their phone to a project so agents can use them. Clients could attach only pictures, and every RPC body is capped at 32 MiB (`rpcReadMaxBytes`), so this needs a chunked upload.

## Acceptance criteria
- A client can upload a file larger than 32 MiB in chunks and resume after a dropped connection from the last acknowledged offset; the finished file is byte-identical (checked via size plus SHA-256).
- Uploads cannot escape the project root or follow symlinks; bad names, oversize files, and non-contiguous chunks are rejected with clear codes.
- The finished path is returned and readable by agents; abandoned partial uploads are reaped.
- Spec (§12 remote clients) and docs/remote-api.md describe the RPCs, limits, and destination.
- Go tests cover the happy path, resume, traversal/symlink refusal, size cap, and cleanup.

## Outcome

- **RPCs and storage.** `BeginUpload`/`UploadChunk`/`GetUpload`/`FinishUpload`/`CancelUpload` (new package `internal/upload`, handlers in `internal/server/upload.go`) send a file in chunks of at most 8 MiB to `<project>/.ycc/uploads/<name>`. Partial uploads persist under `.ycc/uploads/.partial` and resume after drops or daemon restarts.
- **Finishing.** `FinishUpload` verifies an optional SHA-256 and hard-links the file into place, never replacing an existing one (it adds a `-2`, `-3`… suffix). A finishing marker recovers a crash in the middle of finishing.
- **Safety and limits.** All I/O goes through `os.Root`. Names are reduced to a base name without leading dots. Each upload is capped at 16 GiB (a fixed constant rather than the configurable cap first proposed), and `BeginUpload` refuses one that would leave less than 1 GiB free. Each `BeginUpload` also removes partial uploads untouched for a day.
- **Not done.** The optional session announcement was left out; the client passes the returned path on.
- **Verification.** Spec §12 and docs/remote-api.md are updated, and the Go, Swift and web bindings are regenerated. Tests cover resume, crash recovery, confinement and reaping (internal/upload, plus an HTTP test in internal/server). YccKit builds on the Mac. Sol accepted the change after four review rounds. The daemon has not been redeployed.

Commit: Chunked, resumable file upload into a project's .ycc/uploads (0676)
