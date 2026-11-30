# Changelog

What changed for whoever runs this, in the terms they meet it in. Versions are
the tags on the repository; there is no promise that a number in the middle
means less than the one after it.

## Unreleased

### Added

- `clients.<name>.misses_before_alert` — how many graces of silence are
  tolerated before the alert. A flaky link goes `degraded` on the first missed
  beat and only wakes you on the last one. Default 1, which is the old
  behaviour.
- `clients.<name>.beats_before_recovery` — how many check-ins prove a monitor
  is really back. Default 1.
- `/status` reports a state per monitor: `ok`, `degraded`, `recovering`,
  `silent`, `flapping`, `muted`. `degraded` is what "ok, 5m39s ago, 21 seconds
  before the alert" should have said all along.
- Flapping: three or more recoveries inside half an hour become one summary
  instead of a pair of messages per cycle, and further pairs are suppressed
  until the window clears.
- `/status/<secret>?format=json` for dashboards, and `/-/health` for an
  outside watcher. The health check needs no secret and says nothing about
  what is watched.
- `?rtt=<ms>` on a ping records the client's round trip; it appears in
  `/status` and in the alert text. `scripts/by` now passes along the previous
  beat's latency, which is the only way lastseen can learn it.
- `lastseen rm`, `lastseen mute`, `lastseen unmute`, and `/mute` / `/unmute`
  in the chat. A mute takes effect immediately and expires by itself.
- Chat replies follow the sender's locale (`from.language_code`): English for
  `en*`, Russian for `ru*` and for anything missing or unknown. Alerts are not
  translated — they keep the words they always had.

### Changed

- `/status` prints lowercase states in a wider column and appends `rtt` when a
  client reports one. The silent alert now says what was tolerated
  (`tolerated 2m0s ×3`) and the last round trip.
- `lastseen mute` and `lastseen unmute` ask the running daemon over the same
  secret as a ping instead of editing the config, so they no longer need a
  restart. `-url` overrides the address they call.
- The chat answer to `/help` lists the mute commands.
- `make test` is gone: it bind-mounted the working tree into the toolchain
  image, and a mount that resolves elsewhere tests a tree that is not this one.
  `make docker-test` covers the same ground through the build context.

### Fixed

- `lastseen add nas -grace 15m` and `lastseen mute tunnel -for 24h` — the name
  before the flags — used to fail with a usage message: Go's flag package stops
  at the first non-flag, so everything after the name became arguments. The name
  may now sit on either side of the flags, as it is typed in the README.

### Removed

- The alpine runtime image and `make docker-build`. Nothing built, ran or
  tested it: the binary ships under systemd and `make build` exports it from
  the scratch stage.

## v0.3.0 — 2026-09-01

### Added

- `scripts/by`, a periodic check-in client for hosts whose only scheduler is
  cron: one JSON line per tick, `-m` to stop, `.env` next to the script.
- The chat reply prints the second, so two monitors on the same schedule no
  longer look like one check-in.

### Changed

- `.env` is kept out of the repository; `scripts/by` reads the ping URL from it.

## v0.2.0 — 2026-08-22

### Added

- `init` generates the secret, works out the address and prints copy-ready
  URLs; `urls` prints them again and `add` watches one more thing without
  disturbing the secret every existing client uses.

## v0.1.0 — 2026-08-22

First release: a declared list of monitors, one secret path per monitor, one
Telegram message when a monitor goes quiet and one when it returns, a state
file that survives restarts, and a status page.
