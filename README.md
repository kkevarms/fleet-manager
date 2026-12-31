# Fleet Manager

A mining-rig fleet manager built to fix what HiveOS gets wrong: buried navigation,
no honest state visibility, and flight-sheet/multi-miner friction — aimed at being
a public product, not just a personal tool.

## Status

Early, actively being built. Done so far:

- `agent/` — a small Go agent that reads live GPU telemetry (`nvidia-smi`) and
  exposes it over an authenticated HTTP API (`/status`, `/command`), plus a
  bounds-checked power-limit control.
- `agent/minerconfig/` — miner behavior as data, not hardcoded Go: each miner
  (qli, Jetski, OneZeroMiner, WildRig-Multi today) is a JSON profile describing
  how it takes wallet/pool/worker (CLI-flag template or config-file patch), so
  a miner nobody's written code for yet is an upload, not a rebuild. Includes:
  - Per-coin address shape checks, plus a "derive from one real example"
    fallback for coins with no hand-written rule yet (there are thousands of
    coins; we can't write a regex for each one up front).
  - Self-update support via each profile's GitHub Releases source.
- The profile engine is wired into the agent over HTTP (all of it behind the
  access token, see Security):
  - `GET /profiles` — list loaded miner profiles, where each one's files go,
    and whether they are there yet.
  - `POST /flightsheet/render` — render a flight sheet (no side effect).
  - `POST /flightsheet/apply` — render, then actually do it: patch a
    `config_file` miner's own JSON config (dotted-key merge, preserves
    unrelated keys, atomic write), or launch a `cli_args` miner as a tracked
    process and return its pid.
  - `POST /flightsheet/stop` / `GET /flightsheet/running` — manage launched
    processes.
  - A plain functional web UI (`agent/web/`, served at `/`) drives all of the
    above — sign-in, GPU table, flight-sheet form, running-miner list. It's
    deliberately unstyled; it exists to prove the wiring works.
- `design/mockups/` — the polished visual-design mockups (Design Component
  format, from the private Claude artifact): dashboard, settings, flight
  sheet list, and flight-sheet editor with wallet/pool/OC fields. These are
  direction/visual reference, not the real UI above.

All miner/pool/config behavior in here is derived from real, verified launcher
scripts and configs — never invented syntax.

## Not built yet

- The functional UI and the polished mockups are still two separate things —
  no real frontend has been built against the mockup's design yet.
- No profile-upload or coin-shape-derivation UI — the Go APIs
  (`Registry.LoadDir`, `DeriveShape`) exist, nothing calls them yet.
- No checksum verification on self-updated miner binaries, and no installer:
  miners are placed in their folder by hand for now.
- No multi-box/fleet layer yet — one agent instance, one box.

## Security model

The agent controls a machine that holds wallet keys and runs miners as a
privileged user, so it is closed by default:

- **Listens on `127.0.0.1:9400` only.** Reaching it from another computer is a
  deliberate choice (`FLEET_AGENT_ADDR=0.0.0.0:9400`, which logs a warning
  because it is plain HTTP) or, better, an SSH tunnel.
- **Every API call needs the access token** (`Authorization: Bearer <token>`).
  The token is 256 random bits created on first run in `agent.token` (mode 0600).
  Only the static UI files are public; any other path, including ones that do
  not exist, answers 401 without it. A token in the URL is never accepted.
  `fleet-agent token` prints it; `fleet-agent token rotate` replaces it and the
  old one stops working immediately.
- **Requests cannot name files.** `binary_path`, `config_path` and `log_path`
  are gone from the API (sending them is a 400). A miner is the file its
  profile names inside its own folder, `<data>/miners/<profile-id>/`; logs go to
  `<data>/logs/`. Profile ids and file names are validated as bare names when a
  profile is loaded, so a hostile profile cannot point outside that folder.
- **Inputs are validated**: JSON only (`Content-Type: application/json`),
  64 KB cap, unknown fields rejected, no spaces/control characters or leading
  `-` in wallet, pool, algo or worker values, and power limits are checked
  against the range the driver reports for that GPU.
- **Browser hardening**: no CORS headers, a strict Content-Security-Policy (no
  inline script or style), `X-Frame-Options: DENY`, `nosniff`, and no
  `innerHTML` in the UI.
- The data folder must not be writable by other users (the agent refuses to
  start otherwise), logs are mode 0600, config rewrites keep their existing
  mode, and `FLEET_AGENT_*` settings are not passed on to miners.

Data folder: `/var/lib/fleet-agent` when run as root on Linux,
`~/.local/share/fleet-agent` otherwise, `%LOCALAPPDATA%\FleetAgent` on Windows;
override with `FLEET_AGENT_DATA`.

Known gaps: plain HTTP means the token is visible to anyone who can watch the
network if you bind beyond loopback (the pairing and TLS work in the roadmap
replaces that); on Windows the folder's default ACL is what keeps the token
private, since mode bits do not exist there.

## Build

```
cd agent && go build -o fleet-agent .
go test ./...
./fleet-agent         # serves the UI + API on 127.0.0.1:9400
./fleet-agent token   # the token to sign in with
```

Put each miner where the UI tells you (for example
`<data>/miners/wildrig-multi/wildrig-multi`), then apply a flight sheet.
