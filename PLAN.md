# Heating schedules for the Nest thermostat

> **Status: implemented in Go** (see README.md). `service/` is the router
> daemon (stdlib only, static arm64 binary in a scratch container) with `go
> test`; the RouterOS/Caddy/AdGuard packaging lives in the homelab repo under
> `router/nest-schedules/` (TLS terminated
> by Caddy on the router), and the client side lives in `sfos-control-nest`
> (`core/scheduleclient.*`, Schedules pages). Builds run in the `sailfish-sdk`
> distrobox.

Goal: maintain heating schedules from a Sailfish OS app and a laptop, executed
locally on the router, without Google's API (which has no schedule support).

## What we already have

- `sfos-control-nest` (Sailfish app): talks to the thermostat directly through
  Google's Smart Device Management (SDM) API — reads ambient temp/humidity,
  setpoint, HVAC status, eco; sets setpoint/mode. Polls every 1 min (foreground)
  / 5 min (cover). Qt 5.6 core library pattern (`core/` testable without the UI).
- `homelab/router/automations`: a Python container on the RB5009 that already
  runs *light* schedules from `automations.json` (rendered by Ansible, stored on
  `usb1/`), with veth + mount + `build.sh push` + `update.sh` lifecycle. This is
  the template for the new service.
- Network: LAN `172.16.0.0/22`, router `.254`, WireGuard `172.16.30.0/24` and
  `172.16.31.0/24` — the phone reaches LAN services over Wi-Fi or WireGuard.

## Proposed architecture

```
Sailfish app (sfos-control-nest + Schedules page) ─┐
                                                   ├─ https://nest.xs4some.nl ─> Caddy on the router
Laptop (desktop build of the same Qt app, or curl)─┘   (LAN-only, real cert;    (plain HTTP) ─> RB5009 container
                                                       AdGuard rewrites DNS)              "nest-schedules"
                                                                                          │  REST: schedules CRUD + status
                                                             │  scheduler loop (1 min): compute active entry
                                                             v
                                                   Google SDM API (set mode / setpoint)
                                                             ^
                                                   sfos-control-nest (live control, unchanged)
```

### 1. Router container `nest-schedules` (new, modeled on homelab's `router/automations`)

- Python daemon, arm64 image on `codeberg.org/readefries/nest-schedules`,
  own veth (`172.16.3.45/22` style), config mount from `usb1/nest-schedules/`,
  `start-on-boot=yes`, `memory-high=48M`. Same `build.sh` / `update.sh` /
  `rb5009-*.rsc` lifecycle as automations.
- Holds the Google OAuth **refresh token** (one-time consent via the existing
  `tools/nest_auth.py` flow from `sfos-control-nest`; tokens stored on the usb1
  mount, mode 600, rendered by Ansible — never in git).
- Two parts:
  - **Scheduler loop** (every minute): load `schedules.json`, evaluate entries
    for the current weekday + time (support `HH:MM` and `sunrise/sunset±NN` via
    `astral`, same as automations), and *fire once per day* per entry: send
    `ThermostatMode` / `ThermostatTemperatureSetpoint` `:execute` commands to
    the SDM API. "Fire once" means a manual change from the Google Home app or
    the phone holds until the next scheduled event — exactly the semantics the
    light schedules already use.
  - **REST API** (plain HTTP on the container's veth IP, e.g. port 8080):
    `GET/POST/PUT/DELETE /schedules`, `GET /status` (current temp, setpoint, mode,
    last fired entry, last error). LAN/WireGuard-only; router firewall allows
    LAN→container:8080, blocks WAN.

### 2. Schedule model (`schedules.json` on usb1)

```json
{
  "timezone": "Europe/Amsterdam",
  "latitude": 52.0, "longitude": 4.3,
  "schedules": [
    { "name": "morning", "days": ["mon","tue","wed","thu","fri"],
      "time": "06:30", "mode": "heat", "setpoint": 20.0 },
    { "name": "away", "days": ["mon","tue","wed","thu","fri"],
      "time": "08:30", "mode": "eco" },
    { "name": "evening", "days": ["mon","tue","wed","thu","fri","sat","sun"],
      "time": "sunset+30", "mode": "heat", "setpoint": 21.0 }
  ]
}
```

API validates (time format, weekday names, setpoint range, mode enum) and writes
atomically (tmp + rename); scheduler re-reads on SIGHUP or on each API write.

### 3. Sailfish app: extend `sfos-control-nest`

- New `ScheduleClient` in `core/` (Qt Core/Network only, testable against a fake
  server like `fakegoogle.h`): base URL from settings (default
  `http://172.16.3.45:8080`, discoverable later via mDNS `_nest-sched._tcp`),
  bearer token if enabled, CRUD + poll status every minute.
- New "Schedules" page in `app/qml/pages`: list of entries, add/edit/delete,
  enable toggle per entry; live status header (temp, setpoint, mode, heating).
- Live control (dial, eco) keeps using the Google API directly — unchanged.
- Qt 5.6 constraint applies as before.

### 4. Laptop: native Qt client, same code as the phone

- Build the same app for the laptop: `core/` is Qt Core/Gui/Network only and
  already builds off-device (the test suite runs against fakes), and Qt 5.6/QML
  runs on Linux + Wayland under any compositor. So the laptop gets a desktop
  build of the same `ScheduleClient` + Schedules page — one UI codebase for
  phone and laptop, no web server, no JS, no extra port to firewall or back up.
- The container then only needs the plain REST API (no `GET /` page). `curl`
  remains as the zero-effort fallback for quick edits from a terminal.
- (A static web UI served by the container is still an option if you ever want
  to edit schedules from a machine you don't control, but it's not the primary
  laptop client.)

## Challenges and mitigations

1. **SDM API has no schedules** — we execute them ourselves. Consequence: the
   executor must run somewhere with internet *and* Google credentials. The
   router qualifies (it has WAN); the phone alone would stop working when off
   the home network. Accept that the router is the single executor.
2. **Two writers to the thermostat** (router scheduler + phone app + Google
   Home app). Last write wins. Mitigate with fire-once semantics (schedules act
   at their time, not continuously) plus an optional per-entry `"hold_hours"`.
   The API also refuses a setpoint while the thermostat is off or in eco —
   set `ThermostatMode` first, then the setpoint (the phone app already knows
   this; the daemon must too).
3. **OAuth token on the router.** Refresh token lives on the usb1 mount with
   mode 600, rendered by Ansible (like automations secrets), included in the
   existing backup jobs. Consent screen must stay "In production" or refresh
   tokens expire after 7 days; handle `invalid_grant` as "re-run nest_auth.py"
   and surface it in `/status`. Google can revoke tokens unused for ~6 months.
4. **Reachability & security.** Public name `nest.xs4some.nl` (deSEC), real
   certificate via Caddy's DNS-01 like all other sites; AdGuard rewrites the
   name to the router's internal IP for LAN clients, and the Caddy route
   carries the usual `@lan remote_ip 172.16.0.0/22 172.16.30.0/24
   2a02:a457:f2c0::/48` guard (403 otherwise), so the API is LAN/WireGuard-only
   with a publicly trusted cert — no custom CA on the phone. The container
   itself serves plain HTTP on its veth; router firewall lets only Caddy and
   WireGuard reach port 8080 (WAN and guest VLAN dropped). A shared bearer
   token (`api_token` in the usb1 config, entered in the app) stays as a
   second factor on top of TLS.
5. **RouterOS container constraints.** No systemd; arm64-only image; memory
   cap — keep the daemon small (stdlib + `requests`-free HTTP via urllib, or
   reuse the `pip --target` trick from automations' build.sh with `paho`-free
   plain HTTP). Updates follow the stop/remove/re-add `update.sh` dance; the
   veth and mounts survive.
6. **Time & sun.** Container needs `tzdata` and the lat/long for
   sunrise/sunset entries; DST handled via `zoneinfo`, same as automations.
7. **Nest quirks.** Setpoint is refused in eco/off (set mode first); the API
   reports the old value briefly after a command — the daemon should verify by
   re-polling and log mismatches in `/status` rather than hammering retries;
   rate-limit executes (SDM is fine with a few per minute).
8. **Backup/DR.** `schedules.json` + tokens on `usb1/nest-schedules/` — add to
   the router backup job; the git repo keeps a redacted example config only.

## Open issues to decide up front

1. **"Fired today" state must survive container restarts.** The automations
   container is stateless, but the scheduler needs to know which entries already
   fired (a reboot at 06:25 must not skip — or double-fire — the 06:30 entry).
   Persist a small `state.json` (entry name + date last fired) on the usb1
   mount; on startup, fire entries whose time passed less than N minutes ago
   (N ~ 30) and that aren't marked fired.
2. **Eco is a separate trait, not a mode.** The phone app reads
   `ThermostatEco` alongside `ThermostatMode`; setting mode `ECO` is the legacy
   path. The daemon should set eco via the Eco trait (`ecoMode: "MANUAL_ECO"`)
   and heat/cool/off via `ThermostatMode`, matching what the app displays.
3. **Container clock.** Schedules fire on wall-clock time — verify the
   RouterOS container syncs time from the router (or runs its own NTP); a
   container with a stale clock fires everything late or not at all.
4. **Outbound firewall for the new veth.** The container must reach
   `googleapis.com:443` — check the forward chain / src-NAT covers the new
   veth's address, and that DNS (container `dns=`) resolves from inside.
5. **Guest VLAN must not reach the API.** `rb5009-guest-vlan.rsc` exists —
   add an explicit drop for guest → container:8080, not just "allow LAN".
6. **Google Home/Away (auto-away).** Nest may set eco on its own when nobody's
   home; a schedule firing `heat` will override it. Decide whether schedule
   entries should respect `Home/Away` (skip when away) — recommended: yes,
   with a per-entry `"ignore_when_away": true` default.
7. **Concurrent edits.** Phone and laptop can edit at the same time — use
   per-entry endpoints (`PUT /schedules/<name>`) so a whole-file write from one
   client can't clobber the other's change; last write wins per entry, not per
   file.
8. **One thermostat assumption.** `NestClient` picks the first shared
   thermostat; if you ever add more, `schedules.json` needs a device id per
   entry. Note it in the schema now (`"device": "<id>"` optional).

## Rollout order

1. Container skeleton on the router (veth, mount, image build/push, basic
   `/status` that polls the SDM API with the token) — verify it sees the
   thermostat.
2. Scheduler loop with fire-once semantics + `schedules.json` (start with 2–3
   real entries mirroring what you do manually today).
3. REST API + validation + atomic writes.
4. Sailfish `ScheduleClient` + Schedules page in `sfos-control-nest`; desktop
   build of the same app for the laptop (deployed like the phone app is).
5. Firewall rules, backup job, README; observe one week before trusting it.
