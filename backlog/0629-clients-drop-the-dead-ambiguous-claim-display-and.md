---
id: "0629"
title: 'Clients: drop the dead ambiguous-claim display and deprecate ClaimedPath.ambiguous'
status: done
priority: 5
created: "2026-11-26"
updated: "2026-11-30"
depends_on: []
spec_refs: []
---

## Description

Current state: todo, not started. Accepted on 2026-11-28 at 23:30 UTC with the web backlog board's promote action.

Since 0627 (drop `release_claim`; concurrent shell writes are unattributed, `2c8471c6`) the daemon never records ambiguous claims: a path two sessions' shells may have written is left unattributed (unclaimed), and `ListProjectNotices` never sets `ClaimedPath.ambiguous`. The web Live sessions view (`clients/web/src/features/coordination/claims.ts`, `CoordinationPage.tsx`), the iOS view (`clients/ios/App/CoordinationViews.swift`), and `ycc notices` (`cmd/ycc/notices.go`) still split claims into definite and "possibly this session's" groups, which now only matters against an older daemon.

## Acceptance criteria

- No client renders an ambiguous-claim group; the proto field is documented as deprecated.
- Web typecheck/tests pass; iOS builds on the Mac with no new warnings.

## Outcome

Web Live sessions view, iOS LiveSessionRow and `ycc notices` list every claim in one group (no older-daemon split kept); claims.ts, its test and the .ambiguous-claims CSS removed. ClaimedPath.ambiguous is [deprecated = true] with Go/Swift/TS bindings regenerated and internal/web/dist rebuilt; spec §7.3 updated. Verified: go test ./cmd/ycc ./internal/server ./internal/web; web typecheck + 531 tests; iOS Mac simulator build with no Swift warnings.

Commit: 0629: drop the dead ambiguous-claim display (web, iOS, ycc notices); deprecate ClaimedPath.ambiguous
