---
id: "0655"
title: Questions that reference pictures or files show them where the user answers (agent prompt + iOS)
status: done
priority: 2
created: "2026-12-07"
updated: "2026-12-07"
depends_on: []
spec_refs: []
---

## Description

Status: in progress in the chat session that filed it (2026-12-07); accepted by the user there.

## Acceptance criteria

- The agent prompt says question text is Markdown and that a picture or file a question is about
  goes in the question itself (a markdown image line, a backticked path).
- In the iOS answer sheet, a workspace image embedded in a question draws inline and path-like
  code spans and file links are tappable; opening one keeps the sheet and any typed answer.
- The iOS transcript question card renders the prompt as Markdown (inline image, tappable paths),
  pending and answered.
- The question notification line stays readable when the question embeds an image.

The sheet still covers the transcript; making it non-modal is a separate task.

## Outcome

ask_user's description and the image guidance now say question text is Markdown and that a picture or file a question is about goes in the question (question first, then image lines and backticked paths). iOS: the answer sheet installs the session's file-link context, so embedded workspace images draw and paths/links open in a sheet over it with the drafted answer kept; the transcript question card renders the prompt as Markdown (tap gesture instead of a Button so pictures and links stay tappable); a batch summary puts "(+N more)" on its own paragraph after a multi-line prompt; markdown image outlines hug height-capped portrait pictures. Checked on an iPhone 18 Pro simulator against a scratch daemon (single, batch, plain-path, answered, dark); app build clean, YccKit 784 tests pass, orchestrator Go tests pass. The notification line stays readable only through the question-first ordering in the prompt; the daemon's first-line extraction is unchanged. Web needed no change. The sheet still covers the transcript: 0656.

Commit: Questions show the pictures and files they are about (agent prompt + iOS sheet and card)
