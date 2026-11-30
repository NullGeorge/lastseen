# lastseen

A dead-man switch. Things check in over HTTP on a schedule; when one stops,
you get a message in Telegram. Once when it goes quiet, once when it returns.

It exists because a machine cannot report its own death. Anything that watches
itself is blind to the failure that matters most, and silence from a healthy
system looks exactly like silence from a burnt one. So this runs somewhere
else and waits.

```
atsos   ──GET /ping/<secret>/atsos───┐
nas     ──GET /ping/<secret>/nas─────┼──> lastseen ──> Telegram
backup  ──GET /ping/<secret>/backup──┘
```

## What it does and does not do

It reports **absence**, nothing else. The ping carries no payload worth
speaking of: there is no way to attach "disk is 91% full" to it. If a name
stops checking in for longer than its grace, you hear about it.

Each outage produces exactly **one** message. An alert that repeats every tick
is one you learn to ignore, and then it is worth nothing on the day it counts.
A thing that keeps dying and returning is reported as one flapping summary
rather than a pair per cycle, for the same reason.

Nothing is ever sent to the watched machines. The inbound surface is one
secret path per monitor, one status page behind the same secret, and an open
`/-/health` that only says the watchdog itself is up.

## Set it up

`init` generates the secret and works out the address, so nothing has to be
typed by hand and then retyped on every client:

```
$ lastseen init -monitors atsos,nas,backup
wrote /etc/lastseen.conf

atsos                    http://192.168.1.99:9000/ping/K7fQ…/atsos
nas                      http://192.168.1.99:9000/ping/K7fQ…/nas
backup                   http://192.168.1.99:9000/ping/K7fQ…/backup
(status page)            http://192.168.1.99:9000/status/K7fQ…

that address is private, so these urls only work from the same network.
pass -advertise to publish something reachable from outside.
```

The address comes from the route this host would take to the internet, which
is right for a watchdog on the same network as the things it watches and
wrong for anything beyond it. It cannot be worked out in general: the daemon
knows what it binds, not what sits in front of it, and a host can reach the
world by more than one path. When it is wrong, say so once:

```sh
lastseen init -monitors atsos,nas -advertise https://watch.example.com:9000
```

Print the lines again whenever you need them, and add a monitor without
disturbing the secret every existing client already uses:

```sh
lastseen urls
lastseen add nas2
```

`init` refuses to overwrite an existing config. Regenerating the secret would
orphan every client still using the old one, and they would go quiet without
anyone knowing why.

Then point each thing at its own url. Anything able to make an HTTP request
qualifies: a daemon, a cron job, the tail of a backup script.

```sh
curl -sf http://192.168.1.99:9000/ping/K7fQ…/nas
*/5 * * * * curl -sf http://192.168.1.99:9000/ping/K7fQ…/backup
```

Ask who is alive at any time:

```
$ curl -s http://192.168.1.99:9000/status/K7fQ…
atsos                    ok         last seen 41s ago (2026-08-21T09:00:00Z) rtt 12ms
nas                      degraded   last seen 1m12s ago (2026-08-21T08:58:49Z)
backup                   silent     last seen 2h4m ago (2026-08-21T06:56:12Z)
```

The state column is the whole answer:

| state | means |
|---|---|
| `ok` | checked in inside its grace |
| `degraded` | a grace passed with no check-in; the alert limit has not been reached |
| `recovering` | an alert is outstanding and check-ins have started arriving, but not enough of them yet |
| `silent` | past its limit: this is the alarm |
| `flapping` | it came back too many times in half an hour to call them separate incidents |
| `muted` | someone asked not to hear about it; it is still being recorded |

`rtt` is the round trip the client reported on its last beat. lastseen cannot
measure it — a ping travels one way — so it appears only for clients that pass
`?rtt=<ms>`, which `scripts/by` does.

Or ask in the chat, which is where you already are when the thought occurs.
Start it with `-commands` and send `/status` to the bot:

```
atsos: 12 минут назад (12:34:07)
nas: 1 день назад (22.08 10:40:51) — тишина
```

Times are Moscow, whatever zone the watchdog runs in, and the date is shown
only when the moment was not today. Seconds are shown because two things on
the same schedule check in inside the same minute, and a reply that stopped at
the minute made one moment out of two. Only the chat that receives the alerts
is answered at all: anyone else gets no reply, so probing the bot teaches
nothing.

The one command that changes anything is a mute, which is what a reboot needs
when you are holding a phone rather than a shell:

```
/mute nas 30m      → nas молчит до 13:10:00
/unmute nas        → nas снова под наблюдением
```

`/mute` without a duration is an hour. It goes to the same state the command
line writes, so the two cannot disagree, and it takes effect at once — no
restart, which is the whole point of asking from the chat.

Answers follow the sender's language: Telegram reports the client's locale on
every message, `en` and `en-US` get English, everything `ru`-ish gets Russian.
A missing tag, or any other language, also gets Russian — this watchdog spoke
Russian before it knew better, and flipping to English because a client omits
the field would be worse than answering in the wrong language once. Only the
replies are translated; alerts are still English.

The command channel is an outbound long poll, so it opens no port and nothing
about the inbound surface changes.

**One process per bot token may poll for commands.** The Bot API hands each
update to a single `getUpdates` caller: start a second one on the same token
and both ends get `409 Conflict` and lose commands at random. That is why the
flag exists and why it is off by default — this daemon cannot see whether
something else already owns the bot. Share a chat with another bot as much as
you like; do not share a token.

## Choosing the grace period

The watchdog does not count pings, it looks at the last one only. Missing
beats in the middle are invisible; what matters is how long the silence has
lasted. So the grace period is how long one lost ping stays an accident, and
`misses_before_alert` is how many of those you wait out before anyone is woken:

| check-in every | grace | tolerates |
|---|---|---|
| 1m | 3m | two lost pings |
| 2m | 6m | two lost pings |
| 5m | 15m | two lost pings |
| 1h | 3h | two lost hours |

Set it too tight and a flaky network wakes you at night for nothing, which
ends with the alert muted and the watchdog useless.

That table is the plain setting: one grace, alert on it. On a link that drops
for a few minutes and recovers, it produces a pair of messages per drop. The
multiplier is the better knob, because the grace describes the beat and the
multiplier describes your patience:

```sh
lastseen add tunnel -grace 2m -misses 3 -beats 2
```

`misses_before_alert: 3` alerts after three graces of silence — 6m for a 2m
grace — and `/status` says `degraded` from the first one, so a path that is
merely degraded is visible long before the message arrives.
`beats_before_recovery: 2` waits for two check-ins before declaring it back,
because one answered ping on a flapping link is a coincidence.

Both live under `clients.<name>` and default to 1, which is what every config
written before they existed meant.

### Per-client grace

One number cannot serve clients that check in at different rates. A tunnel
pinged every two minutes and a backup that runs hourly want 6m and 3h, and a
single value would either wake you for a missed ping or hide a dead tunnel for
an hour. So the grace is set per client, with the config-wide one as the
default:

```sh
lastseen init -monitors tunnel,backup -clients tunnel=6m,backup=3h
```

The same thing through `add`, which does not disturb the secret:

```sh
lastseen add nas -grace 15m
```

`-clients` takes `name=grace`. A name with no entry falls back to the
process-wide `-grace`, so a config written before this existed keeps its
meaning.

The startup log prints the graces actually in force, so a spread is not
mistaken for a single number:

```
listening on :9000, alerting after tunnel=6m0s backup=3h0m0s of silence from: tunnel, backup
```

## When it flaps, and when it is over

A monitor that dies and comes back three times in half an hour is not three
incidents. The third recovery is reported as one summary — how many outages,
over what window, how long they averaged — and the pairs stop until the window
clears:

```
tunnel is flapping
4 outages in 30m0s, average 2m10s
further pairs are suppressed until the window clears
```

Meanwhile `/status` says `flapping` rather than flickering between `ok` and
`silent`, so the one fact that matters — this link is not well — survives the
minute you look at it.

Taking a machine out of service used to mean editing the config by hand:

```sh
lastseen mute tunnel -for 24h    # silence it, keep recording it
lastseen unmute tunnel
lastseen rm tunnel               # stop watching it entirely
```

`mute` and `unmute` ask the running daemon over the same secret as a ping, so
they take effect immediately and the state has one writer; `-url` points them
at a daemon whose advertise address is not reachable from where you are. The
mute is an instant, not a duration, so restarting does not lengthen it and it
expires without anyone remembering to unmute. `rm` edits the config and needs a
restart like `add`, and it refuses to remove the last monitor, because a
watchdog with nothing to watch is not one.

## Endpoints

| path | answers |
|---|---|
| `/ping/<secret>/<name>` | records a check-in; `?rtt=<ms>` records the client's round trip |
| `/status/<secret>` | one line per monitor, as above |
| `/status/<secret>?format=json` | the same as JSON, for a dashboard or a script |
| `/-/health` | `{"ok":true}`, no secret |

The last one is deliberately open: an outside watcher has to be able to tell
lastseen dying from everything under it going quiet, and asking that must not
require the key that lets you silence every alarm. It says nothing about the
monitors.

## Names and the secret

`-monitors` is a declared list, not something clients register into. A name
that has never checked in is still reported after one grace period, because a
client that died before its first ping is exactly the case worth catching. A
name that is not on the list gets a 404 and changes nothing.

One secret covers every monitor. Whoever holds it can ping on behalf of any
name, including a dead one, which would hold its alert down. That is fine when
the secret stays inside your own network and worth knowing before it does not.

Two more things to know before you paste the URL anywhere:

- Any HTTP method counts as a check-in. A link preview or a browser prefetch
  will silence an alert, so keep the URL out of chats and dashboards that
  fetch links.
- The secret is part of the path, so it lands in the access log of any reverse
  proxy you put in front and in the shell history of whoever runs the curl.

## Install

```sh
make build                                    # dist/lastseen, via Docker
install -m 0755 dist/lastseen /usr/local/bin/
install -m 0644 configs/lastseen.service /etc/systemd/system/

printf 'BOT_TOKEN=...\nCHAT_ID=...\n' > /etc/lastseen.env
chmod 600 /etc/lastseen.env

lastseen init -monitors atsos,nas -clients nas=15m   # writes /etc/lastseen.conf, 0600
systemctl daemon-reload && systemctl enable --now lastseen
```

Credentials come from the environment. systemd reads `EnvironmentFile` as root
before dropping privileges, so the file stays unreadable to the service user,
and the token never appears in the process arguments where `ps` would show it
to everyone.

## Build and test

No local Go toolchain is required; everything runs in Docker.

```sh
make docker-test   # go test ./...
make build         # dist/lastseen
make version       # what the next build will stamp
```

Versions come from `git describe`, stamped through `-ldflags`. `lastseen
version` reports it and so does the startup log.

## State

Last-seen, the alerted flag, the beats counted towards a recovery and the
recoveries inside the flap window are persisted, so restarting the watchdog
neither forgets an outstanding alert nor sends a duplicate, and a restart
mid-flap does not reset the count. A corrupt state
file is refused at start-up rather than treated as a fresh install, because
starting empty would re-announce outages you have already been told about.

Dropping a name from `-monitors` stops watching it; its old entry in the state
file is simply ignored.
