# Fleet Manager

A mining-rig fleet manager built to fix what HiveOS gets wrong: buried navigation,
no honest state visibility, and flight-sheet/multi-miner friction — aimed at being
a public product, not just a personal tool.

## Status

Early, actively being built. Done so far:

- `agent/` — a small Go agent that reads live GPU telemetry (`nvidia-smi`) and
  exposes it over HTTP (`/status`, `/command`), plus a power-limit control.
- `agent/minerconfig/` — miner behavior as data, not hardcoded Go: each miner
  (qli, Jetski, OneZeroMiner, WildRig-Multi today) is a JSON profile describing
  how it takes wallet/pool/worker (CLI-flag template or config-file patch), so
  a miner nobody's written code for yet is an upload, not a rebuild. Includes:
  - Per-coin address shape checks, plus a "derive from one real example"
    fallback for coins with no hand-written rule yet (there are thousands of
    coins; we can't write a regex for each one up front).
  - Self-update support via each profile's GitHub Releases source.
- The profile engine is now wired into the agent for real, over HTTP:
  - `GET /profiles` — list loaded miner profiles.
  - `POST /flightsheet/render` — render a flight sheet (no side effect).
  - `POST /flightsheet/apply` — render, then actually do it: patch a
    `config_file` miner's real JSON config on disk (dotted-key merge,
    preserves unrelated keys), or launch a `cli_args` miner as a tracked
    process and return its pid.
  - `POST /flightsheet/stop` / `GET /flightsheet/running` — manage launched
    processes.
  - A plain functional web UI (`agent/web/index.html`, served at `/`) drives
    all of the above — GPU table, flight-sheet form, running-miner list.
    It's deliberately unstyled; it exists to prove the wiring works.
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
- No checksum verification on self-updated miner binaries.
- No multi-box/fleet layer yet — one agent instance, one box.

## Build

```
cd agent && go build -o fleet-agent .
go test ./...
./fleet-agent   # serves the UI + API on :9400 (FLEET_AGENT_ADDR to override)
```
