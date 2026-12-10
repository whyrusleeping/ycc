---
id: "0679"
title: Fix flaky TestReopenKeepsClaimedReportWhenSupervisionLost TempDir cleanup
status: proposed
priority: 4
created: "2026-12-10"
updated: "2026-12-10"
depends_on: []
spec_refs: []
---

## Description
internal/tools `TestReopenKeepsClaimedReportWhenSupervisionLost` (supervised_reopen_test.go) fails intermittently with a TempDir cleanup error, "directory not empty" (its job_1 dir). This happens under full `go test ./...` load and on clean HEAD too: 0591's outcome reports 2-4 failures in 20 runs. A job supervisor process probably still writes into the session's jobs dir after the test returns. Stray `session.test __ycc-job-supervisor` processes from TestReopenWithoutExitEvidenceKeepsLease* were also still running hours after their tests on 2026-12-10, which suggests a related leak.

Source: project memory m-dngnzdt4i1wn ("Under full `go test ./...` load, internal/tools TestReopenKeepsClaimedReportWhenSupervisionLost can fail with a TempDir cleanup "directory not empty" (job_1 dir) yet passes with `go test -count=2 ./internal/tools` on HEAD too; treat it as a pre-existing flake, not a regression."). Retire that note once this lands.

Acceptance:
- [ ] The root cause is identified: what still writes into, or holds, the job dir after the test ends.
- [ ] `go test -count=50 -run TestReopenKeepsClaimedReportWhenSupervisionLost ./internal/tools` passes, and it also passes under parallel load (for example alongside `go test ./...`).
- [ ] The tests leave no `__ycc-job-supervisor` processes running after they exit.

## Acceptance criteria

## Work log
