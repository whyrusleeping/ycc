---
id: "0661"
title: 'iOS: native push (APNs) in the ycc app, plus an external alert intake (Alertmanager webhook)'
status: done
priority: 3
created: "2026-12-09"
updated: "2026-12-10"
depends_on: []
spec_refs:
    - spec.md#14
    - docs/design/ios-client.md
    - docs/remote-api.md#Notify
---

## Description

Owner decision (2026-12-09, wheeler session s_even-crocus-294a event 391, 04:23 UTC, while working wheeler task 0022 "Deliver pipeline alerts to a person": "File a ycc task for native APNs push in the ycc app; use ntfy until then"). Owner-facing pushes should come from the ycc app itself, with no third-party app. This reverses the choice in docs/design/ios-client.md ("Notifications": ntfy-compatible webhooks avoid APNs infrastructure); update that section and the spec when this lands.

Current state: todo, not started. Today:
- ycc's notifier (`internal/notify`, from 0142, daemon-side webhook notifications) posts ntfy-compatible webhooks with a `ycc://session/<id>` Click header (0186, iOS deep links). The app has no push channel, so it sees nothing until it is opened.
- `[notify]` in the owner's daemon config is empty, so ycc sends no pushes today. In wheeler on 2026-12-09, a question asked at 01:13 waited until 03:01.
- Wheeler routes its Prometheus alerts through Alertmanager to ntfy, as a stopgap until this lands (wheeler 0022). Alertmanager posts its standard webhook JSON to a URL from a file, so switching is a config edit on wheeler's side.

Scope:
1. **APNs sender in the daemon.** Token-based auth: a .p8 key, key ID and team ID, stored in secrets the way other credentials are (never logged or sent to clients). Use HTTP/2 to api.push.apple.com, with the sandbox host for development and TestFlight builds. The notifier gets APNs as a sink beside (or instead of) the webhook, with the same event kinds, per-kind mute and best-effort async delivery. Payloads carry the `ycc://` route and short text, never a bearer token.
2. **Device registration.** The app requests notification permission, registers with APNs, and sends its device token and environment to the daemon over an authenticated RPC. The daemon keeps tokens per device, drops a token when APNs answers 410/Unregistered, and lets the user list and remove devices in settings.
3. **Tap routing.** A notification tap goes through the existing path-driven router (0288, iOS navigation router), the same as `ycc://` links.
4. **External alert intake.** An authenticated daemon endpoint accepts an Alertmanager webhook (v4 JSON) and pushes one notification per group:
   - Firing page/crit alerts: time-sensitive, with sound.
   - Warn alerts: passive, no sound.
   - Resolved alerts: a short follow-up.

   The notification's title is the alert name with a count, and its body the summaries plus the first description. Pushes are attributed to a project, so mute settings apply per project. Optionally, a project notice is posted so the alert also shows in the app's notice board.
5. **Docs.** Update docs/remote-api.md, docs/design/ios-client.md and a short how-to for pointing Alertmanager at the intake. The intake's credential is a file, so Alertmanager can use `url_file` or `authorization.credentials_file`.

## Acceptance criteria

- Moved to 0680 (on-device checks, blocked on the owner): a `question` push reaching the owner's iPhone with the app not running and its tap opening the session; a test Alertmanager group arriving there (page with sound, warn silent, the page's resolve).
- An unregistered or expired device token is dropped without blocking other deliveries. The webhook notifier keeps working when APNs is not configured.
- Go tests cover payload building, kind/priority mapping, Alertmanager parsing and token pruning. YccKit tests cover registration. Mac `xcodebuild` passes.

## Outcome

The daemon notifier delivers to two sinks: the existing ntfy webhook (format unchanged) and token-based APNs (an ES256 provider JWT, HTTP/2, concurrent per-device pushes). Dead tokens (410, BadDeviceToken, DeviceTokenNotForTopic) are pruned only for the exact registration that was sent and only when APNs's invalidation time is not older than it. The payload holds the ycc:// route with ?server= and short text, and is kept within 4 KiB after JSON encoding. Other additions: an `alert` kind, `notify.mute_projects`, and RegisterPushDevice/ListPushDevices/RemovePushDevice backed by an owner-only push-devices.json. An unreadable file disables only APNs and registration. POST /hooks/alertmanager has its own bearer token and sends one notification per group: pages are time-sensitive with sound, warnings passive, resolves a passive follow-up. Notification credential names are scrubbed from child environments. In iOS: permission and APNs registration, PushRegistrar (with YccKit tests), notification taps routed through the deep-link router, foreground banners, and Settings → Notifications. Deep links that name another saved server, session or project, now rebuild the landing view on that client. Docs updated: spec §14, remote-api (including the Alertmanager how-to) and ios-client. Verified with go test ./..., a scratch daemon over curl, YccKit swift test, Mac xcodebuild test, and the simulator: a real sandbox token registered, a time-sensitive banner appeared with the app not running, and session and project links opened across two daemons. The two on-device acceptance criteria moved to 0680, which is blocked on the owner's APNs key and iPhone.

Commit: Native APNs pushes to the iOS app, push-device RPCs and settings, and an authenticated Alertmanager intake (0661; on-device checks split to 0680)
