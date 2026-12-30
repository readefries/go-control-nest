# nest-schedules

Heating schedules for the Google Nest thermostat, executed on the router.
Google's Smart Device Management API has no schedule support, so a small Go
daemon runs as a container on the RB5009, holds the OAuth refresh token, and
applies the schedules to the thermostat through the API. The Sailfish OS app
([sfos-control-nest](https://github.com/readefries/sfos-control-nest)) shows and controls the thermostat and
edits the schedules over the daemon's REST API, so only the daemon talks to Google.
Caddy exposes it as HTTPS to the LAN and to known client certificates; `curl` works
too.
See [PLAN.md](PLAN.md) for the design and the challenges.

## Layout

| Path | What |
|------|------|
| `service/` | The Go daemon (stdlib only): `main.go` wiring + scheduler loop, `scheduler.go` model/validation/fire-once, `preheat.go` learning when to start, `sun.go` NOAA sunrise/sunset, `sdm.go` Google SDM client, `api.go` REST API. Tests: `go test .` |
| `schedules.example.json` | Config template (schedules, timezone, credentials). |
| `container/` | `Containerfile` (scratch image with the static arm64 binary), `build.sh` (tests + cross-build in the `sailfish-sdk` distrobox, then `podman build`; `push` publishes). |

Router-side config (RouterOS `.rsc`, Caddy site, AdGuard rewrite, redacted
`config.example.json`, `update.sh`) lives in the private homelab repo under
`router/nest-schedules/`, next to the other router workloads.

The daemon is a single static binary (CGO disabled, embedded tzdata), so the
container image is `scratch` — nothing to patch, ~8 MB.

## Behaviour

- Entries fire **once per day** at their time (`HH:MM`, `sunrise±N`, `sunset±N`),
  in chronological order. A restart within `NESTSCHEDULES_CATCHUP` minutes
  (default 30) after the time still fires the entry (`state.json` on the config
  mount remembers what fired today); longer outages don't fire stale entries.
- Modes: `heat`/`cool`/`heatcool` (with `setpoint` / `cool_setpoint`), `eco`
  (via the Eco trait), `off`. Mode is set before the setpoint, because the API
  refuses a setpoint while off or in eco.
- Entries skip when the home is Away unless `ignore_when_away: false`.
- `"preheat": true` on a `heat` entry makes its time the moment the room should be **warm**.
  The daemon records how long each heating run takes (room temperature at the start and
  end, target, outside temperature; the last 60 are kept in `heating.json` next to
  `state.json`) and starts that much early, at most 5 hours and never before the entry
  ahead of it. Runs that were cut short count too, by how far they got. Until there are
  enough runs it leans on a built-in guess. It doesn't preheat while Away (as above).
- The outside temperature comes from [Open-Meteo](https://open-meteo.com), every half
  hour: that sends it the config's coordinates, rounded to two decimals. Set
  `NESTSCHEDULES_WEATHER` to use another server with the same API.
- Manual changes from the Google Home app or the phone hold until the next
  scheduled event (fire-once semantics, like the light schedules in homelab).

## REST API (plain HTTP on the container; Caddy terminates TLS on the LAN)

- `GET /status` — thermostat snapshot and when it was taken (`updated`), last fired
  entries, last error. Google is asked once a minute, and when a client asks; if that
  fails, the last snapshot stays, next to the error.
- `GET /heating` — what preheating goes by: the recorded runs, minutes per degree at the
  current outside temperature, and when each preheated entry would start if the room
  stayed as it is now.
- `POST /thermostat` — change one thing now: `{"setpoint": 20.5}`,
  `{"mode": "heat"}` (or `off`, `cool`, `heatcool`) or `{"eco": true}`. 502 with
  Google's reason when it refuses, e.g. a setpoint while in eco.
- `GET /schedules` — all entries.
- `POST /schedules` — create (validated server-side, 400 on invalid).
- `PUT /schedules/<name>` — replace one entry (per-entry, so phone and laptop
  edits don't clobber each other); `enabled`/`ignore_when_away` keep their old
  values when omitted.
- `DELETE /schedules/<name>`.

Auth: `Authorization: Bearer <api_token>` when `api_token` is set in the config.

## Deploy

1. One-time Google consent on a machine with a browser, using
   `sfos-control-nest/tools/nest_auth.py`; put the result in `tokens.json`
   (`{"refresh_token": ...}`, mode 600). Keep the consent screen "In production",
   or refresh tokens expire after 7 days.
2. Render `schedules.example.json` → `usb1/nest-schedules/config.json`
   (Ansible in homelab), copy `tokens.json` next to it.
3. `container/build.sh push`, then apply the RouterOS config from the homelab
   repo (`router/nest-schedules/rb5009-nest-schedules.rsc`: veth `172.16.3.45`,
   mounts, container, firewall notes). In the same repo: the Caddy site block
   for `nest.xs4some.nl` (`@lan` guard, `reverse_proxy 172.16.3.45:8080`) goes in
   `linux/caddy/Caddyfile`, and the matching split-horizon entry goes in
   `router/adguard/AdGuardHome.yaml` `rewrites:` (answer `172.16.3.50`, the
   router VIP in front of edge ingress) — a name is rewritten if and only if its
   Caddy route is LAN-only. The container needs NATed WAN access for
   googleapis.com. Image updates: `build.sh push`, then
   `router/nest-schedules/update.sh <tag>` on the router.
4. In the app: Schedules → Service settings → `https://nest.xs4some.nl` (the
   default) and the `api_token`.

## Development

```sh
distrobox enter sailfish-sdk -- sh -c 'cd ~/git/foss/nest-schedules/service && go test -v .'
container/build.sh            # tests + arm64 build + image
```
