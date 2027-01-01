# Fleet Manager

A mining-rig fleet manager built to fix what HiveOS gets wrong: buried navigation,
no honest state visibility, and flight-sheet/multi-miner friction — aimed at being
a public product, not just a personal tool.

## Quick start (one hub, any number of rigs)

The **hub** is the dashboard you open in a browser. It runs on any one computer
on your network (it does not need a GPU). Each mining computer runs the
**agent** and joins the hub with a short code. One line sets each of them up.

1. **On the hub computer**, run the installer. On Linux (in a terminal):
   ```
   curl --proto '=https' --tlsv1.2 -fsSL https://github.com/kkevarms/fleet-manager/releases/latest/download/install.sh | sudo sh -s -- hub
   ```
   On Windows, open PowerShell as Administrator and run:
   ```
   [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; & ([scriptblock]::Create((New-Object Net.WebClient).DownloadString('https://github.com/kkevarms/fleet-manager/releases/latest/download/install.ps1'))) hub
   ```
   It installs the hub, starts it, and prints the address and a **setup code**.
   Open the address. Your browser warns once about the certificate (the hub made
   it for itself); continue, enter the setup code, and choose a password.
2. In the dashboard press **Add a rig**, pick **Linux** or **Windows**, and copy
   the line it shows. It already contains a join code.
3. **On each mining computer**, paste that line (with `sudo` on Linux it asks for
   your password once; on Windows use PowerShell as Administrator). It installs
   the agent, starts it, and pairs it with your hub. Put the miner program in its
   folder under the agent's data folder (if it is missing, the dashboard shows
   the exact path).
4. The rig appears in the dashboard within a few seconds, with a short pairing
   code. Check that it matches the one the installer printed, press **Accept**,
   then **Set up mining**. That is it.

To update later, run the installer again (the first line above for the hub, and
on a rig `curl ... install.sh | sudo sh -s -- agent` without a code; the
dashboard's line is pinned to the hub's own version, so use a fresh one from an
updated hub, or the newest release as in the first line). Your settings and data
stay. Prefer to read the script before running it? Download `install.sh` (or
`install.ps1`) from the [releases page](https://github.com/kkevarms/fleet-manager/releases),
open it, then run `sudo sh install.sh hub`. On Windows, in PowerShell as
Administrator: `Unblock-File .\install.ps1; powershell -ExecutionPolicy Bypass -File .\install.ps1 hub`.
More in [Installing](#installing).

By hand, without the installer: build the two programs (see [Build](#build)), run
`fleet-hub`, press **Add a rig**, tick **The agent is already installed on this
computer**, and run the command it shows on the rig, then start `fleet-agent`.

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
- No checksum verification on self-updated miner binaries, and no miner
  download: miners are placed in their folder by hand for now.
- No hosted relay (the protocol is built so one is just a hub at another
  address, see Hub security model).
- A miner that crashes while the agent is running is not restarted: the agent
  starts what it was told to mine after the agent itself restarts (a reboot, an
  update), not after a miner's own crash. Supervising miners is not built yet.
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
- **Mining comes back after a restart.** When the agent starts a miner it writes
  the request down in `<data>/plan.json` (mode 0600, refused if others can read
  it or it is a link): only what that miner uses, which can include a wallet
  address and a pool access token, so treat it like `agent.token`. After the
  agent starts again (a reboot, a power cut, an update) it reads the file and
  starts the miners in it once the rig has had ten seconds to bring up its GPU
  driver, going through every check an apply from the dashboard goes through, so
  a file that was edited can do no more than a request could. A miner counts as
  resumed once it has stayed up for 30 seconds; one that is not installed yet or
  stops sooner is tried again after 20 s, 40 s, 90 s and 3 min, and then left
  for the next start. Keeping a miner alive after that is not built: one that
  crashes later stays down. **Stop** on the dashboard (which lists a miner that
  is waiting to start again, and cancels it) or from the hub removes it from the
  file, a plan from the hub replaces it, and deleting the file cancels it. A
  miner applied from the dashboard is added to the miners still running and
  replaces ones that were only waiting or had stopped. A miner already running
  outside the agent (started by hand, or left over after the agent was killed)
  is left alone on Linux and tried again later (it must be the miner program
  itself: one run through a wrapper script is not recognised); elsewhere the agent cannot
  tell, so do not start the same miner by hand on a rig whose agent has a plan.
  A file the agent cannot trust (damaged, from a newer agent, readable by
  others) is moved to `plan.json.unreadable`, kept private, and logged; a miner
  the agent only configures (qli) is never in the file. `fleet-agent leave`
  keeps the plan: the rig still mines after a restart.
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
  with the agent). The restarted agent starts the miner again from `plan.json`
  (see above) and, on Linux, leaves one it can see running alone; it does not
  take over a running miner or watch it.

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
  dashboard says Stop; the result says so. Supervising miners is not built yet,
  and the installer does not do it.
- The agent's memory of finished commands is in RAM, so a restarted agent may
  run a repeated command again once; the hub's rules above keep that rare.
- The certificate lasts ten years and is not rotated. If it is replaced, rigs
  must join again.
- State and the command queue are in memory or one JSON file: fine for a home
  farm, not for hundreds of rigs. Sessions and queued commands are lost when the
  hub restarts (rigs keep mining and reconnect by themselves).
- One administrator, no roles. Not tested on Windows hardware yet.

## Installing

`install/install.sh` (Linux) and `install/install.ps1` (Windows) are the
installers behind the one-line commands. A release (a version tag such as
`v0.2.0`, built by `.github/workflows/release.yml`) publishes, for 64-bit
Intel/AMD Linux and Windows and for 64-bit ARM Linux, the two programs, both
installers stamped with that version, and a `SHA256SUMS` file. Nothing can be
downloaded until the first tag is pushed.

What each installer does, and no more:

- Downloads the program for this computer and **checks it against `SHA256SUMS`**.
  A mismatch, a missing or doubled entry, or a program that will not run stops it
  before anything is installed. The installer and the programs come from the
  same release, so they always match; a hub's "Add a rig" line pins the hub's own
  version for the same reason. Both files come from the project's GitHub
  release over HTTPS, so the checksum protects against a damaged or swapped
  download, not against a release published by someone who controls the
  project's repository.
- **Linux.** Installs `fleet-agent` into `/usr/local/bin`, runs it as a systemd
  service as root (it has to control the GPUs), and keeps its data in
  `/var/lib/fleet-agent`. The hub is different: it listens on your network, so it
  runs as its own user, `fleet-hub`, with no rights and a locked-down service
  (`ProtectSystem=strict`, no capabilities, can write only
  `/var/lib/fleet-hub`). Its program is root's, in
  `/usr/local/libexec/fleet-manager`, and `fleet-hub` in `/usr/local/bin` is a
  small script that runs the hub's own commands as that user, so
  `sudo fleet-hub reset-password` just works. Optional settings go in
  `/etc/fleet-manager/agent.env` or `hub.env`, which updates never overwrite;
  the service files themselves are written back the way the installer makes them
  each time it runs, so use those settings files or `systemctl edit` for your own
  changes. The installer sets its own umask, so folders come out the same
  whatever the root shell's umask is. If the hub was run by hand as root before,
  its data is handed to the `fleet-hub` user. Miner programs go in
  `/var/lib/fleet-agent/miners/<miner name>/` (use sudo; the dashboard shows the
  exact path).
- **Windows.** Installs to `C:\Program Files\FleetManager`, keeps data in
  `C:\ProgramData\FleetAgent` or `FleetHub` (the agent's folder is open only to
  Administrators and SYSTEM; the hub's also lets LOCAL SERVICE, the account the
  hub runs as, change it), and starts the programs at boot as scheduled tasks:
  the agent as SYSTEM, the hub as LOCAL SERVICE with a firewall rule for the
  private network only. It sets the machine-wide settings `FLEET_AGENT_DATA` and
  `FLEET_HUB_DATA` so the tasks and the commands you run later find the same
  data; if a task does not pick the setting up at once, the installer says so,
  and one restart of Windows fixes it. It does not change your PATH, so run the
  programs by their full path. To run the one-liner from a script, add
  `; exit $LASTEXITCODE` after it, so a failure is the script's exit code.
- Running it again updates in place and restarts the service only if something
  changed. **Restarting the agent stops a miner it started** (the service owns
  its processes); the installer says so. The new agent starts it again from its
  saved plan after a few seconds. An agent from before this feature has no saved
  plan, so after the first update to this version start mining once from the
  dashboard.
- `--join` pairs a rig, also one that is paired already: that is how a rig the
  hub has forgotten (removed, or its hub rebuilt) gets back in, with a new code
  from **Add a rig**. The old pairing is replaced; remove the rig on the old hub
  too. If the code does not work (it was used or has expired), the rig keeps the
  pairing it had.
- Uninstall: `install.sh uninstall agent|hub` (`install.ps1 uninstall agent|hub`)
  removes the program and service and keeps your data, your settings file and
  (the hub) its user; add `--purge` (`-Purge`) to delete them too. It deletes
  only a folder with the expected name that holds a file the program made, and
  never one reached through `..`. Without the file, pipe the installer in the
  way you installed it: `curl ... install.sh | sudo sh -s -- uninstall agent`
  (on Windows add `uninstall agent` after the one-liner instead of `agent`).
- `--no-service` (`-NoService`) installs the program and does not set up a
  service or start anything. (On Linux the hub still gets its own user, its data
  folder and the `fleet-hub` command.)
- The hub's `FLEET_INSTALL_BASE` setting changes only where the installer
  *script* in the dashboard's line comes from. The programs it downloads still
  come from the project's GitHub release unless `FLEET_BASE_URL` is set on the
  rig.
- Every path and name that reaches a service file or a command (including
  `FLEET_*` settings, `--join` and `--version`) is limited to plain characters
  and checked first. The whole Linux script is one function started by its last
  line, so a download that is cut short does nothing (the Windows script works
  the same way). As root, the Linux installer only runs an installed program to
  ask its version when that program, and its folder, can be changed by root alone.

Tested by `go test ./install`: the Linux script runs for real, as `curl | sh`
would, against the real hub and agent (only systemd is a stand-in that starts
the program from the unit file the installer wrote): install, pair, update,
uninstall, tampered and malformed downloads, hostile input, a script cut short
at every byte (under sh, and bash on a sample), strict umasks, an update that was
cut short, a service that will not start, the download options, the exact
service files, and dash and bash. With `FLEET_INSTALLER_TEST_USERS=1` and root
(a CI job does this), it also creates the hub's user and checks the hub runs as
it. The Windows script's logic runs in PowerShell 7 on
Linux (`install/windows_harness.ps1`) with the Windows-only calls (scheduled
tasks, `icacls`, the firewall, the registry) replaced by stand-ins. **Those calls
have never run on Windows,** and neither have the workflows in `.github/`.

Known gaps: a rig remembers the hub's address from the moment it joined, so give
the hub computer a fixed address (a reservation on your router) or have it use a
name (`FLEET_HUB_ADVERTISE`) before you add rigs; Linux needs systemd for the service (otherwise it installs the
program and says how to start it); no macOS, no 32-bit or Windows-on-ARM
builds; the agent on Windows writes no log file when started at boot (if it does
not stay running the installer runs it in front of you and shows why); Windows
Defender may delete miners (the installer prints the folder to exclude).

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
