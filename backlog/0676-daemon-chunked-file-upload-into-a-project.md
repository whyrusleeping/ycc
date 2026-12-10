---
id: "0676"
title: 'Daemon: chunked file upload into a project'
status: todo
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md
---

## Description
Status: todo, not started. Accepted by the user on 2026-12-11 (session s_… this conversation: "lets add a 'send file to project' flow"). Blocks the iOS share flow task that depends on it.

## Why
The user wants to send arbitrary files, typically a large zip, from their phone to a project so agents can use them. Today clients can attach only JPEG/PNG/GIF/WebP pictures to session input (spec §12). Every RPC body is capped at 32 MiB (`rpcReadMaxBytes`, internal/daemon/serve.go), so one unary request cannot carry a large file.

## Proposed design (agent inference, settle during implementation)
- Chunked, resumable upload over the existing authenticated Connect API, for example `BeginUpload(project, file_name, size, sha256?)` → `upload_id`; `UploadChunk(upload_id, offset, bytes)` with chunks well under the RPC cap (about 4–8 MiB); `FinishUpload(upload_id)` → final project-relative path. Optionally add `AbortUpload`. A plain streaming HTTP PUT endpoint behind the same bearer auth is an acceptable alternative if it fits admission and auth more simply. Record the choice in the spec.
- Destination: an owner-only, git-ignored directory inside the project, e.g. `.ycc/uploads/<file_name>`. The file name is sanitized (base name only, no traversal or hidden-path tricks), and collisions get a suffix rather than an overwrite. Partial data lives in a temp file and is renamed into place only on finish. Stale partial uploads are cleaned up after a bounded age.
- Bounds: a configurable per-file maximum (default on the order of a few GiB), and a refusal when free disk space would drop too low. Chunk offsets must be contiguous; a duplicate chunk at an already-written offset is idempotent so clients can retry.
- Optional, if cheap: a `session_id` on finish that appends a user-visible note to that session's input ("Uploaded `<path>` (N MB)") so the agent learns of the file without the user retyping the path.

## Acceptance criteria
- A client can upload a file larger than 32 MiB in chunks and resume after a dropped connection from the last acknowledged offset; the finished file is byte-identical (checked via size plus SHA-256).
- Uploads cannot escape the project root or follow symlinks; bad names, oversize files, and non-contiguous chunks are rejected with clear codes.
- The finished path is returned and readable by agents; abandoned partial uploads are reaped.
- Spec (§12 remote clients) and docs/remote-api.md describe the RPCs, limits, and destination.
- Go tests cover the happy path, resume, traversal/symlink refusal, size cap, and cleanup.

## Work log
