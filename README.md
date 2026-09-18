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

It reports **absence**, nothing else. The ping carries no payload: there is no
way to attach "disk is 91% full" to it. If a name stops checking in for longer
than the grace period, you hear about it.

Each outage produces exactly **one** message. An alert that repeats every tick
is one you learn to ignore, and then it is worth nothing on the day it counts.

Nothing is ever sent to the watched machines. The only inbound surface is one
secret path per monitor, and every other request is a 404.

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
atsos                                    ok      last seen 41s ago (2026-08-21T09:00:00Z)
nas (Synology)                           ok      last seen 1m12s ago (2026-08-21T08:58:49Z)
backup (Nightly backup)                  SILENT  last seen 2h4m ago (2026-08-21T06:56:12Z)
```

Or ask in the chat, which is where you already are when the thought occurs.
Start it with `-commands` and send `/status` to the bot:

```
atsos: 12 минут назад (12:34:07)
nas: 1 день назад (22.08 10:40:51) — тишина
```

Times are Moscow, whatever zone the watchdog runs in, and the date is shown
only when the moment was not today. Seconds are shown because two things on
the same schedule check in inside the same minute, and a reply that stopped at
the minute made one moment out of two. The reply is read only: there is no
command that changes anything, and only the chat that receives the alerts is
answered at all. Anyone else gets no reply, so probing the bot teaches nothing.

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
lasted. So the grace period is how you express "how many lost pings are still
an accident":

| check-in every | grace | tolerates |
|---|---|---|
| 1m | 3m | two lost pings |
| 2m | 6m | two lost pings |
| 5m | 15m | two lost pings |
| 1h | 3h | two lost hours |

Set it too tight and a flaky network wakes you at night for nothing, which
ends with the alert muted and the watchdog useless.

### Per-client grace

One number cannot serve clients that check in at different rates. A tunnel
pinged every two minutes and a backup that runs hourly want 6m and 3h, and a
single value would either wake you for a missed ping or hide a dead tunnel for
an hour. So the grace is set per client, with the config-wide one as the
default:

```sh
lastseen init -monitors tunnel,backup \
  -clients tunnel=6m:DE2 exit,backup=3h:Nightly backup
```

The same thing through `add`, which does not disturb the secret:

```sh
lastseen add nas -grace 15m -description "Synology"
```

`-clients` takes `name=grace[:description]`. A name with no entry falls back
to the process-wide `-grace`, so a config written before this existed keeps
its meaning. The description is only ever printed: on the status page and in
the chat reply, where `wg1-de2` says less than `wg1-de2 (DE2 exit)`.

The startup log prints the graces actually in force, so a spread is not
mistaken for a single number:

```
listening on :9000, alerting after tunnel=6m0s backup=3h0m0s of silence from: tunnel, backup
```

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

lastseen init -monitors atsos,nas \           # writes /etc/lastseen.conf, 0600
  -clients nas=15m:Synology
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

Last-seen and the alerted flag are persisted, so restarting the watchdog
neither forgets an outstanding alert nor sends a duplicate. A corrupt state
file is refused at start-up rather than treated as a fresh install, because
starting empty would re-announce outages you have already been told about.

Dropping a name from `-monitors` stops watching it; its old entry in the state
file is simply ignored.
