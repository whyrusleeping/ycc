---
id: "0680"
title: Verify native APNs push and the Alertmanager intake on the owner's iPhone
status: blocked
priority: 3
created: "2026-12-10"
updated: "2026-12-10"
depends_on:
    - "0661"
spec_refs: []
---

## Description
Split from 0661 (iOS native push and Alertmanager intake), whose code, tests and simulator checks landed. These are 0661's two on-device acceptance criteria, which need the owner's Apple account and phone.

Owner steps (unblock condition):
1. Create an APNs auth key (.p8) in the Apple Developer account. Note its key ID and the team ID.
2. On the daemon host, run `tr -d '\n' < AuthKey_<KEYID>.p8 | ycc token set YCC_APNS_KEY` and add `[notify.apns]` with `key_id`, `team_id` and `key_env = "YCC_APNS_KEY"` to ycc.toml. For the intake, store a token (`ycc token set YCC_ALERT_TOKEN`) and add `[notify.alertmanager]` with `token_env` and `project`. docs/remote-api.md ("RegisterPushDevice", "Alertmanager intake") has the recipe.
3. Restart the daemon on a build that includes 0661.
4. Install a build with the push entitlement on the iPhone (Xcode or TestFlight; automatic signing adds the Push capability to the App ID), connect it, and allow notifications. Settings → Notifications should show "Registered".

## Acceptance criteria
- The ycc app on the owner's iPhone receives a `question` push from a real session while the app is not running, and tapping it opens that session.
- A test Alertmanager group posted to the intake arrives on the phone: a page alert with sound, a warn alert silent, and the page's resolve.
- Afterwards wheeler 0022 can point its Alertmanager receiver at the intake instead of ntfy.sh.

## Work log
