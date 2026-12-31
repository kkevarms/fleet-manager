# Fleet Manager

A mining-rig fleet manager built to fix what HiveOS gets wrong: buried navigation,
no honest state visibility, and flight-sheet/multi-miner friction — aimed at being
a public product, not just a personal tool.

## Quick start (one hub, any number of rigs)

The **hub** is the dashboard you open in a browser. It runs on any one computer
on your network (it does not need a GPU). Each mining computer runs the
**agent** and joins the hub with a short code.

1. On the hub computer, start it and note the **setup code** it prints:
   ```
   fleet-hub
   ```
   Open the address it prints. Your browser warns once about the certificate
   (the hub made it for itself); continue, enter the setup code, and choose a
   password.
2. In the dashboard press **Add a rig**. It shows a command like
   `fleet-agent join FM1.eyJ2…`.
3. On the mining computer, put the miner program in its folder under the agent's
   data folder (if it is missing, the dashboard shows the exact path), run that
   command, then start the agent: `fleet-agent`.
4. The rig appears in the dashboard within a few seconds, with a short pairing
   code. Check that it matches the one the `join` command printed, press
   **Accept**, then **Set up mining**. That is it.

Windows and Linux use the same commands (`fleet-agent.exe` on Windows). A
one-line installer that also sets up the service is the next step on the
roadmap; until then the two programs are run by hand.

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
- `hub/` — the dashboard and the rig registry: HTTPS with a certificate it makes
  for itself, a setup code and password, join codes, per-rig keys, rigs you
  accept one by one, and a few commands (start/change a mining plan, stop mining,
  set a GPU power limit). Status and commands travel over the agent's own
  outbound connection, so rigs need no open ports.
- `agent/hublink.go` — `fleet-agent join <code>` and the link that reports to the
  hub and runs its commands through the same checks as the local web page.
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
- No installer or service setup yet; no hosted relay (the protocol is built so
  one is just a hub at another address, see Hub security model).
- The hub shows live status and runs three commands. History, alerts,
  profitability and overclock presets are not built.

## Security model

The agent controls a machine that holds wallet keys and runs miners as a
privileged user, so it is closed by default:

- **Listens on `127.0.0.1:9400` only.** Reaching it from another computer is a
  deliberate choice (`FLEET_AGENT_ADDR=0.0.0.0:9400`, which logs a warning
  because it is plain HTTP) or, better, an SSH tunnel.
- **Every API call needs the access token** (`Authorization: Bearer <token>`).
  The token is 256 random bits created on first run in `agent.token` (mode 0600).
  Only the four static UI files are public; any other path, including ones that
  do not exist, answers 401 without it. A token in the URL is never accepted,
  and the UI does not use one: you paste the token into the sign-in form once
  per browser. `fleet-agent token` prints it; `fleet-agent token rotate`
  replaces it and the old one stops working immediately (the commands never
  create a token or folder of their own: run them as the same user, with the
  same `FLEET_AGENT_DATA`, as the agent; for a system service that is
  `sudo fleet-agent token`).
- **Requests cannot name files.** `binary_path`, `config_path` and `log_path`
  are gone from the API (sending them is a 400). A miner is the file its
  profile names inside its own folder, `<data>/miners/<profile-id>/`; logs go to
  `<data>/logs/`. Profile ids and file names are validated as bare names when a
  profile is loaded (no directories, no Windows device names, no `.bat`/`.cmd`/
  script launchers), and profile templates can only insert flight-sheet fields,
  so a hostile profile cannot point outside that folder or compute anything.
- **Inputs are validated**: JSON only (`Content-Type: application/json`),
  64 KB cap, unknown fields rejected, no spaces/control characters or leading
  `-` in wallet, pool, algo or worker values, blank values a profile always
  uses are refused instead of overwriting a working config, and power limits
  are checked against the range the driver reports for that GPU.
- **Browser hardening**: no CORS headers, a strict Content-Security-Policy (no
  inline script or style), `X-Frame-Options: DENY`, `nosniff`, and no
  `innerHTML` in the UI.
- **Files**: the agent refuses to start if the data folder (or its `miners/`
  and `logs/`) belongs to another user or can be written by one, and refuses to
  launch a miner that, or whose folder, another user owns or can write (on a
  root agent that includes group-write; root-owned files are always trusted).
  Logs are mode 0600, config rewrites are atomic and keep their existing mode,
  and `FLEET_AGENT_*` settings are not passed on to miners.
- **Operations**: `nvidia-smi` calls time out after 10 s and run one at a time,
  rejected requests are logged at most once per 10 s with the path quoted, and
  every change to the rig is logged as an `audit:` line (never a wallet, token
  or request body).

Data folder: `/var/lib/fleet-agent` when run as root on Linux,
`~/.local/share/fleet-agent` otherwise, `%LOCALAPPDATA%\FleetAgent` on Windows;
override with `FLEET_AGENT_DATA`.

Known gaps (each one is on the roadmap, not hidden):

- Plain HTTP: if you bind beyond loopback, anyone who can watch the network
  sees the token. Leave the agent on its default loopback address; the hub
  link (HTTPS, pinned) is how rigs are meant to be managed from elsewhere.
- Shared machines: another local user can start their own server on port 9400
  while the agent is down, and an open browser tab would send them the token.
  Run the agent on a machine you do not share with untrusted users, until the
  hub replaces browser-to-agent tokens.
- Windows: there are no Unix owner and mode bits, so the folder's default ACL
  under `%LOCALAPPDATA%` is what keeps the token private, and the ownership
  checks above do not run there. Windows is built and vetted but has not been
  tested on a real Windows machine yet.
- A miner the agent started keeps running if you stop the agent by hand, and a
  restarted agent does not find it again (as a systemd service the miners stop
  with the agent). Supervising and re-adopting miners comes with the service
  installer.

## Hub security model

The hub can tell every rig what to run, so it is closed by default too:

- **HTTPS with a self-made certificate.** Browsers warn once. Agents do not rely
  on that: the join code carries the certificate's SHA-256 fingerprint and an
  agent only talks to a hub whose certificate matches it (no certificate
  authority, no hostname check, no proxies from the environment, no redirects).
  `fleet-hub fingerprint` shows it.
- **First sign-in needs the setup code** (printed on the hub computer's console;
  stored salted and slow-hashed like a password, single use), then a password of
  at least 12 characters (PBKDF2-SHA256, 600,000 rounds). Setup and sign-in
  guesses are counted before the slow hash runs, so a burst of parallel guesses
  cannot slip through: five tries, then waits that double up to 15 minutes, per
  address (an IPv6 address counts as its /64), plus a cap on all addresses
  together. Forwarding headers are ignored, since anyone can forge them. Joining
  has its own counter, so guessing passwords cannot stop a rig from joining and
  a join does not reset the password counter.
- **Forgot the password?** On the hub computer run `fleet-hub reset-password`.
  It signs every browser out and cancels every open join code, because those
  are what you would be worried about. Rigs that already joined stay paired:
  look through the dashboard for any you do not recognise and remove them. The
  command only works on an existing hub (it prints which data folder it changed
  and never creates one), so run it as the user that runs the hub.
- **Dashboard sessions** are random and kept in memory. They live in a session
  cookie (`HttpOnly`, `Secure`, `SameSite=Strict`, gone when the browser
  closes), end after 12 hours without the owner clicking or typing (the page
  polling for updates does not count, so a dashboard left open on a TV signs
  out), never last more than 7 days, and die when the password changes. Every
  change must be JSON from the page itself (checked with `Sec-Fetch-Site` and
  `Origin`). Everything except the four page files and the sign-in/join routes
  answers 401, including paths that do not exist.
- **Joining**: a join code lasts up to two hours and works for 1 to 20 rigs; the
  hub stores only its hash, and you can see the open ones in the dashboard and
  cancel any of them. A new rig is *pending* until you accept it: it gets its
  own 256-bit key (shown to it once, stored as a hash), receives no commands,
  and cannot change what the dashboard shows about it. **Check the pairing
  code**: `fleet-agent join` prints a short code such as `K7Q-2MD` (and the
  agent logs it), and the dashboard shows the same code next to the waiting rig.
  If a stranger used a leaked join code, their rig shows a code that does not
  match anything you typed. Removing a rig revokes its key at once.
- **Commands carry no file paths and no shell**: a plan is miner, algorithm,
  pool, worker and wallet. The hub validates it with the same rules as the
  agent, and the agent validates it again and checks that the miner is installed
  before it stops anything that is running. Pool access tokens are held in
  memory only, never written to `hub.json`.
- **A rig cannot break the dashboard**: what a rig reports is cleaned (no
  control, invisible or direction-changing characters), bounded, and its
  numbers are clamped to what a real card could say. A rig that checks in many
  times a second gets 429.
- **At-least-once delivery**: commands are retried if a rig does not answer, but
  only for 30 minutes, and never on top of a newer command that has already
  finished (an old "start" cannot undo a newer "stop"). The agent remembers the
  ones it has run, so a repeat is not run twice (a restarted agent forgets).
- **Files**: `hub.json`, `key.pem` and the data folder are private (mode 0600/
  0700) and refused if others can read or write them.

Hub data folder: `/var/lib/fleet-hub` (root on Linux), `~/.local/share/fleet-hub`,
or `%LOCALAPPDATA%\FleetHub`; override with `FLEET_HUB_DATA`. Settings:
`FLEET_HUB_ADDR` (default `0.0.0.0:9500`), `FLEET_HUB_ADVERTISE` (the name or IP
rigs should use, optionally with a port or as a URL; default: this computer's
LAN address, or the listen address if you bound to one address).

Power limits go through `nvidia-smi`. If the driver stops answering, the agent
keeps checking in and, for a minute, refuses further power limits straight
away, so a Stop is never stuck behind them.

What a plan does depends on the miner. For miners the agent starts itself
(`cli_args`, such as OneZero and WildRig) it stops the miners it started and
starts the new one, and reports failure if the miner exits straight away. For
miners that run from their own config file (such as the Qubic client) it only
updates the config and tells you the miner must be restarted; it leaves other
miners alone, and the dashboard does not count "no miner running" as a fault.

Known gaps:

- The hub is meant for a network you trust. Anyone who can reach the port can
  try the sign-in form (throttled) but nothing else, and anyone on the network
  can also hold a join code they find. Do not forward the port to the
  internet; a hosted relay is the planned way to reach it from outside. Many
  people behind one shared address (an office) share one throttle.
- The agent only stops miners it started itself. One you started by hand, or
  one that was running before the agent last restarted, keeps running when the
  dashboard says Stop; the result says so. Supervising miners comes with the
  service installer.
- The agent's memory of finished commands is in RAM, so a restarted agent may
  run a repeated command again once; the hub's rules above keep that rare.
- The certificate lasts ten years and is not rotated. If it is replaced, rigs
  must join again.
- State and the command queue are in memory or one JSON file: fine for a home
  farm, not for hundreds of rigs. Sessions and queued commands are lost when the
  hub restarts (rigs keep mining and reconnect by themselves).
- One administrator, no roles. Not tested on Windows hardware yet.

## Build

```
go build -o fleet-agent ./agent
go build -o fleet-hub ./hub
go test ./...                 # the end-to-end test in e2e/ builds and runs both
./fleet-hub                   # dashboard on https://<this computer>:9500
./fleet-agent join <code>     # code from the dashboard's "Add a rig"
./fleet-agent                 # reports to the hub; local UI + API on 127.0.0.1:9400
./fleet-agent token           # the token for the agent's own local page
```

Put each miner where the UI tells you (for example
`<data>/miners/wildrig-multi/wildrig-multi`), then apply a flight sheet.
