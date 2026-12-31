"use strict";

const $ = (id) => document.getElementById(id);

// h() builds DOM nodes. Text always goes in as text, never as markup, so
// nothing a rig reports (its name, its GPUs) can inject anything into the page.
function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") e.className = v;
    else if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? "" : v);
  }
  for (const kid of kids.flat()) {
    if (kid === null || kid === undefined || kid === false) continue;
    e.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return e;
}

class ApiError extends Error {
  constructor(message, status) { super(message); this.status = status; }
}

async function api(method, url, body) {
  const opts = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") {
    // always JSON, even an empty object: the hub refuses anything else
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body === undefined ? {} : body);
  }
  let r;
  try {
    r = await fetch(url, opts);
  } catch {
    throw new ApiError("Cannot reach the hub. Is it still running?", 0);
  }
  const text = await r.text();
  let data = null;
  try { data = JSON.parse(text); } catch { /* not JSON */ }
  if (r.status === 401 && !url.startsWith("/api/login") && !url.startsWith("/api/setup")) {
    sessionEnded();
    throw new ApiError("Your session ended. Sign in again.", 401);
  }
  if (!r.ok) throw new ApiError((data && data.error) || "The hub answered with an error (" + r.status + ").", r.status);
  return data;
}

// ---- screens ----------------------------------------------------------------

let pollTimer = null;
let generation = 0; // bumps when a signed-in period ends, so answers that arrive late are ignored
let refreshing = false;
let pointerDown = 0; // when a press started (0 = none): the list is not rebuilt under a click that has started
let current = null; // latest /api/state
let profiles = [];
const openDetails = new Set(); // rig ids whose GPU table is open

function show(name) {
  for (const s of ["loading", "setup", "login", "dash"]) $("screen-" + s).classList.toggle("hidden", s !== name);
  $("signOut").classList.toggle("hidden", name !== "dash");
  if (name !== "dash") {
    stopPolling();
    generation++;
  }
}

function stopPolling() {
  if (pollTimer) clearInterval(pollTimer);
  pollTimer = null;
}

function banner(msg) {
  $("banner").textContent = msg || "";
  $("banner").classList.toggle("hidden", !msg);
}

let toastTimer = null;
function toast(msg) {
  $("toast").textContent = msg;
  $("toast").classList.remove("hidden");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => $("toast").classList.add("hidden"), 4000);
}

// Leave nothing sensitive in the page once nobody is signed in.
function clearEverything() {
  generation++;
  current = null;
  profiles = [];
  openDetails.clear();
  for (const d of document.querySelectorAll("dialog")) if (d.open) d.close();
  for (const i of document.querySelectorAll("input")) i.value = "";
  $("rigs").replaceChildren();
  $("newRigs").replaceChildren();
  $("openCodes").replaceChildren();
  $("openCodesBox").classList.add("hidden");
  $("headline").textContent = "";
  $("aboutUrl").textContent = "";
  $("aboutFp").textContent = "";
  $("planMiner").replaceChildren();
  $("powerGpu").replaceChildren();
}

function sessionEnded() {
  clearEverything();
  show("login");
  $("loginError").textContent = "Your session ended. Please sign in again.";
}

async function start() {
  banner("");
  show("loading");
  let s;
  try {
    s = await api("GET", "/api/session");
  } catch (e) {
    show("loading");
    banner(e.message);
    return;
  }
  if (s.state === "setup") { show("setup"); $("setupCode").focus(); }
  else if (s.state === "login") { show("login"); $("loginPassword").focus(); }
  else { await enterDashboard(); }
}

async function enterDashboard() {
  show("dash");
  const gen = generation;
  try {
    profiles = await api("GET", "/api/profiles");
  } catch (e) { if (e.status !== 401) banner(e.message); }
  if (gen !== generation) return;
  await refresh();
  if (gen !== generation) return;
  stopPolling();
  pollTimer = setInterval(refresh, 3000);
}

async function refresh() {
  if (refreshing) return;
  refreshing = true;
  const gen = generation;
  try {
    const s = await api("GET", "/api/state");
    if (gen !== generation) return; // signed out while this was on its way
    if (!s || typeof s !== "object" || !Array.isArray(s.rigs)) throw new ApiError("The hub sent something this page does not understand.", 0);
    banner("");
    render(s);
  } catch (e) {
    if (gen === generation && e.status !== 401) banner(e.message);
  } finally {
    refreshing = false;
  }
}

// pointerDown is when a press started, or 0. A press whose release never
// arrives (a context menu opened on it, the window lost focus) must not freeze
// the page, so it counts for three seconds at most.
document.addEventListener("pointerdown", () => { pointerDown = Date.now(); }, true);
for (const ev of ["pointerup", "pointercancel", "dragend", "contextmenu"]) document.addEventListener(ev, () => { pointerDown = 0; }, true);
window.addEventListener("blur", () => { pointerDown = 0; });
document.addEventListener("visibilitychange", () => { pointerDown = 0; });

// The page polls in the background, which does not count as the owner being
// there. Real clicks and keys tell the hub so (at most once a minute), which is
// what keeps the session from going idle.
let lastPing = 0;
function ping() {
  const now = Date.now();
  if (now - lastPing < 60000 || !pollTimer) return;
  lastPing = now;
  api("POST", "/api/activity").catch(() => {});
}
for (const ev of ["pointerdown", "keydown"]) document.addEventListener(ev, ping, true);

// busy() ignores a second press while the first is still being handled.
async function busy(btn, fn) {
  if (!btn || btn.disabled) return;
  btn.disabled = true;
  try { return await fn(); } finally { btn.disabled = false; }
}
const acting = new Set(); // rig actions in flight, so a double click sends one

// ---- forms: setup, login, logout ------------------------------------------------

$("setupForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const err = $("setupError");
  err.textContent = "";
  const pw = $("setupPassword").value;
  if (pw !== $("setupPassword2").value) { err.textContent = "The two passwords are not the same."; return; }
  if (pw.length < 12) { err.textContent = "Use at least 12 characters."; return; }
  try {
    await api("POST", "/api/setup", { code: $("setupCode").value, password: pw });
  } catch (e) { err.textContent = e.message; return; }
  for (const id of ["setupCode", "setupPassword", "setupPassword2"]) $(id).value = "";
  await enterDashboard();
});

$("loginForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  $("loginError").textContent = "";
  try {
    await api("POST", "/api/login", { password: $("loginPassword").value });
  } catch (e) { $("loginError").textContent = e.message; return; }
  $("loginPassword").value = "";
  await enterDashboard();
});

$("signOut").addEventListener("click", async () => {
  try { await api("POST", "/api/logout"); } catch { /* the cookie may already be gone */ }
  clearEverything();
  show("login");
  $("loginPassword").focus();
});

// ---- the dashboard ------------------------------------------------------------

const HEALTH = {
  mining: { icon: "●", word: "Mining" },
  idle: { icon: "‖", word: "Idle" },
  offline: { icon: "✖", word: "Offline" },
  hot: { icon: "▲", word: "Too hot" },
  new: { icon: "★", word: "New" },
};

function ago(iso) {
  if (!iso) return "never";
  const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  if (s < 10) return "just now";
  if (s < 90) return s + " s ago";
  if (s < 5400) return Math.round(s / 60) + " min ago";
  if (s < 172800) return Math.round(s / 3600) + " h ago";
  return Math.round(s / 86400) + " days ago";
}

function render(s) {
  current = s;
  const hd = $("headline");
  hd.textContent = s.headline;
  hd.className = "headline" + (s.rigs.some((r) => r.state === "accepted") ? (s.attention > 0 ? " attn" : " ok") : "");
  $("aboutUrl").textContent = s.hub.url;
  $("aboutFp").textContent = s.hub.fingerprint;

  const pending = s.rigs.filter((r) => r.state === "pending");
  const accepted = s.rigs.filter((r) => r.state === "accepted");
  $("rigsTitle").classList.toggle("hidden", accepted.length === 0);
  $("empty").classList.toggle("hidden", s.rigs.length !== 0);
  if (pointerDown && Date.now() - pointerDown < 3000) return; // rebuilding now would swallow the click that has started; the next poll catches up

  const focused = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
  $("newRigs").replaceChildren(...pending.map(newRigCard));
  $("rigs").replaceChildren(...accepted.map(rigCard));
  const codes = s.enrollments || [];
  $("openCodesBox").classList.toggle("hidden", codes.length === 0);
  $("openCodes").replaceChildren(...codes.map(codeRow));
  // Put the keyboard focus back only if the rebuild took it away, and without
  // scrolling: a button the owner pressed earlier must not pull the page back
  // every few seconds.
  const lost = !document.activeElement || document.activeElement === document.body;
  if (focused && lost && !document.querySelector("dialog[open]")) {
    const again = document.querySelector('[data-key="' + CSS.escape(focused) + '"]');
    if (again) again.focus({ preventScroll: true });
  }
}

function codeRow(c) {
  const mins = Math.max(0, Math.round((new Date(c.expires).getTime() - Date.now()) / 60000));
  const key = c.id + ":revoke";
  return h("div", { class: "joiner row" },
    h("p", {}, "Join code for " + c.uses_left + (c.uses_left === 1 ? " more rig" : " more rigs") + ", ends in " + mins + " min"),
    h("button", { type: "button", class: "quiet", "data-key": key, disabled: acting.has(key), onclick: () => actOn(key, "/api/enrollments/" + encodeURIComponent(c.id) + "/revoke", {}, "Join code cancelled.") }, "Cancel code"));
}

function newRigCard(r) {
  const who = r.host.hostname || "A computer";
  const where = [r.host.os && r.host.arch ? r.host.os + " " + r.host.arch : "", r.remote ? "from " + r.remote : "", "joined " + ago(r.joined)].filter(Boolean).join(" · ");
  const acceptKey = r.id + ":accept";
  return h("div", { class: "card joiner" },
    h("div", {},
      h("p", {}, h("strong", {}, who), " wants to join your fleet."),
      h("p", { class: "muted" }, where),
      h("p", {}, "Pairing code ", h("strong", { class: "mono" }, r.pairing_code), ". It must match the pairing code the installer (or ", h("code", {}, "fleet-agent join"), ") showed on that computer. Accept only if it does.")),
    h("div", { class: "buttons" },
      h("button", { type: "button", class: "quiet", "data-key": r.id + ":reject", onclick: () => confirmRemove(r, "Reject this rig?", "It will be forgotten and its key stops working.") }, "Reject"),
      h("button", { type: "button", class: "primary", "data-key": acceptKey, disabled: acting.has(acceptKey), onclick: () => act(r, "accept", null, "Accepted. It is part of your fleet now.") }, "Accept"),
    ));
}

function rigCard(r) {
  const hl = HEALTH[r.health] || HEALTH.idle;
  const stats = [];
  if (r.online) {
    stats.push(stat(r.gpus.length, r.gpus.length === 1 ? "GPU" : "GPUs"));
    if (r.gpus.length) {
      stats.push(stat(Math.round(r.power_w), "W"));
      stats.push(stat(Math.round(r.max_temp_c), "°C hottest"));
    }
  }
  stats.push(stat(ago(r.last_seen), "last heard"));

  const sub = [r.host.hostname, r.host.os && r.host.arch ? r.host.os + " " + r.host.arch : "", r.host.agent_version ? "agent " + r.host.agent_version : ""].filter(Boolean).join(" · ");

  const planLine = r.plan
    ? h("div", { class: "plan" }, "Plan: ", h("strong", {}, r.plan.miner), " on ", r.plan.algo, " at ", r.plan.pool_url,
        r.plan_managed ? h("div", { class: "muted" }, "The agent only edits this miner's config; restart the miner on the rig to use the new settings.") : null)
    : (r.health === "idle" ? h("div", { class: "plan muted" }, "No mining plan yet. Press Set up mining to start.") : null);

  const cmds = r.commands.length
    ? h("ul", { class: "cmds" }, r.commands.map((c) => h("li", { class: c.state === "failed" ? "failed" : "" }, commandLine(c))))
    : null;

  const gpuTable = r.gpus.length
    ? h("details", { open: openDetails.has(r.id), ontoggle: (ev) => { if (ev.target.open) openDetails.add(r.id); else openDetails.delete(r.id); } },
        h("summary", {}, "GPU details"),
        h("table", {},
          h("thead", {}, h("tr", {}, ["#", "Card", "Temp", "Power", "Limit", "Load"].map((t) => h("th", {}, t)))),
          h("tbody", {}, r.gpus.map((g) => h("tr", {},
            h("td", {}, g.index), h("td", {}, g.name), h("td", {}, Math.round(g.temp_c) + " °C"),
            h("td", {}, Math.round(g.power_w) + " W"), h("td", {}, Math.round(g.power_limit_w) + " W"), h("td", {}, g.util_pct + " %"))))))
    : null;

  return h("div", { class: "card rig" },
    h("div", { class: "rig-head" },
      h("div", {}, h("h3", {}, r.name), h("div", { class: "rig-sub" }, sub)),
      h("span", { class: "chip " + r.health }, hl.icon + " " + hl.word)),
    r.gpu_error ? h("div", { class: "plan muted" }, "GPU data unavailable: " + r.gpu_error) : null,
    h("div", { class: "stats" }, stats),
    planLine,
    cmds,
    h("div", { class: "rig-actions" },
      h("button", { type: "button", class: "primary", "data-key": r.id + ":plan", onclick: () => openPlan(r) }, r.plan ? "Change mining" : "Set up mining"),
      h("button", { type: "button", "data-key": r.id + ":stop", disabled: acting.has(r.id + ":stop"), onclick: () => act(r, "stop", {}, "Stop sent. The rig stops within a few seconds.") }, "Stop mining"),
      h("button", { type: "button", "data-key": r.id + ":power", onclick: () => openPower(r), disabled: r.gpus.length === 0 }, "Power limit"),
      h("button", { type: "button", class: "quiet", "data-key": r.id + ":rename", onclick: () => openRename(r) }, "Rename"),
      h("button", { type: "button", class: "quiet", "data-key": r.id + ":remove", onclick: () => confirmRemove(r, "Remove " + r.name + "?", "The rig is forgotten and can no longer talk to the hub. Miners already running on it keep running until you stop them there.") }, "Remove")),
    gpuTable);
}

function stat(value, label) {
  return h("div", { class: "stat" }, h("b", {}, value), h("span", {}, label));
}

function commandLine(c) {
  const state = { queued: "waiting for the rig", sent: "sent to the rig", ok: "done", failed: "failed" }[c.state] || c.state;
  // what the rig said is shown for a success too ("nothing of mine was running" is news)
  return c.title + " — " + state + (c.detail && (c.state === "failed" || c.state === "ok") ? ": " + c.detail : "");
}

// actOn() runs one dashboard action. A second press of the same button while
// the first is still on its way does nothing.
async function actOn(key, url, body, doneMessage) {
  if (acting.has(key)) return;
  acting.add(key);
  const gen = generation;
  try {
    await api("POST", url, body);
    if (doneMessage && gen === generation) toast(doneMessage);
  } catch (e) { if (e.status !== 401 && gen === generation) toast(e.message); }
  finally { acting.delete(key); }
  if (gen === generation) await refresh();
}

function act(r, action, body, doneMessage) {
  return actOn(r.id + ":" + action, "/api/rigs/" + encodeURIComponent(r.id) + "/" + action, body === null ? {} : body, doneMessage);
}

// ---- dialogs --------------------------------------------------------------------

function ask(title, text, yes) {
  $("confirmTitle").textContent = title;
  $("confirmText").textContent = text;
  $("confirmYes").textContent = yes || "Yes";
  const d = $("dlgConfirm");
  d.returnValue = "";
  return new Promise((resolve) => {
    d.addEventListener("close", () => resolve(d.returnValue === "yes"), { once: true });
    d.showModal();
  });
}

async function confirmRemove(r, title, text) {
  if (await ask(title, text, "Yes, remove it")) await act(r, "remove", {}, "Removed.");
}

// Add a rig
let addCommands = {};
let addOS = "linux";
const addHow = {
  linux: "Open a terminal on the rig and paste this. It asks for your password once (sudo), installs the agent, and starts it.",
  windows: "Open PowerShell as Administrator on the rig (right-click it, Run as administrator) and paste this.",
};
const addHowInstalled = {
  linux: "Open a terminal on the rig and paste this. It only pairs the agent that is already there with this hub.",
  windows: "Open PowerShell as Administrator on the rig and paste this. It only pairs the agent that is already there with this hub.",
};
function showAddCommand() {
  const installed = $("addInstalled").checked;
  $("addLinux").setAttribute("aria-pressed", String(addOS === "linux"));
  $("addWindows").setAttribute("aria-pressed", String(addOS === "windows"));
  $("addHow").textContent = (installed ? addHowInstalled : addHow)[addOS];
  const set = installed ? addCommands.pair : addCommands;
  $("addCommand").value = (set && set[addOS]) || "";
}
for (const k of ["linux", "windows"]) {
  $("add" + k[0].toUpperCase() + k.slice(1)).addEventListener("click", () => { addOS = k; showAddCommand(); });
}
$("addInstalled").addEventListener("change", showAddCommand);
// Enter in the box would close the dialog, and the command could not be shown again.
$("addCommand").addEventListener("keydown", (ev) => { if (ev.key === "Enter") ev.preventDefault(); });
$("addRig").addEventListener("click", () => {
  $("addStep1").classList.remove("hidden");
  $("addStep2").classList.add("hidden");
  $("addError").textContent = "";
  addCommands = {};
  addOS = "linux";
  $("addInstalled").checked = false;
  $("addCommand").value = "";
  $("dlgAdd").showModal();
});
$("dlgAdd").addEventListener("close", () => { addCommands = {}; $("addCommand").value = ""; });
$("addMake").addEventListener("click", (ev) => busy(ev.currentTarget, async () => {
  $("addError").textContent = "";
  try {
    const r = await api("POST", "/api/enrollments", { uses: Number($("addUses").value), minutes: 60 });
    addCommands = { linux: r.command, windows: r.command_windows, pair: { linux: r.command_pair, windows: r.command_pair_windows } };
    showAddCommand();
    $("addExpiry").textContent = "This code works for one hour, for up to " + r.uses + (r.uses === 1 ? " rig." : " rigs.");
    $("addStep1").classList.add("hidden");
    $("addStep2").classList.remove("hidden");
    $("addCommand").focus();
    $("addCommand").select();
    refresh();
  } catch (e) { $("addError").textContent = e.message; }
}));
$("addCopy").addEventListener("click", async () => {
  const box = $("addCommand");
  box.select();
  try {
    await navigator.clipboard.writeText(box.value);
    toast("Copied.");
  } catch {
    toast("Press Ctrl+C (or Cmd+C) to copy.");
  }
});

// Mining plan
let planRig = null;
function profileById(id) { return profiles.find((p) => p.id === id); }

function syncPlanFields() {
  const p = profileById($("planMiner").value);
  const req = (p && p.required) || [];
  $("planHint").textContent = p ? "Needs: " + (req.length ? req.join(", ").replace(/_/g, " ") : "nothing special") : "";
  $("planTokenRow").classList.toggle("hidden", !(p && (p.needs_token || req.includes("wallet.access_token"))));
}
$("planMiner").addEventListener("change", syncPlanFields);

function openPlan(r) {
  if (!profiles.length) { toast("No miner profiles are available."); return; }
  planRig = r;
  $("planTitle").textContent = "Mining on " + r.name;
  $("planMiner").replaceChildren(...profiles.map((p) => h("option", { value: p.id }, p.display_name)));
  $("planError").textContent = "";
  for (const id of ["planAlgo", "planPool", "planWorker", "planWallet", "planWallet2", "planToken"]) $(id).value = "";
  if (r.plan) {
    if (profileById(r.plan.miner)) $("planMiner").value = r.plan.miner;
    $("planAlgo").value = r.plan.algo;
    $("planPool").value = r.plan.pool_url;
    $("planWorker").value = r.plan.worker;
    $("planWallet").value = r.plan.wallet_primary;
  } else {
    $("planWorker").value = r.name.replace(/[^A-Za-z0-9_.-]/g, "-").slice(0, 32);
  }
  syncPlanFields();
  $("dlgPlan").showModal();
}
function closePlan() {
  for (const id of ["planWallet2", "planToken"]) $(id).value = "";
  $("dlgPlan").close();
}
$("planCancel").addEventListener("click", closePlan);
$("dlgPlan").addEventListener("close", () => { for (const id of ["planWallet2", "planToken"]) $(id).value = ""; });
$("planForm").addEventListener("submit", (ev) => {
  ev.preventDefault();
  busy(ev.submitter || $("planForm").querySelector("button[type=submit]"), async () => {
  $("planError").textContent = "";
  const plan = {
    miner: $("planMiner").value,
    algo: $("planAlgo").value.trim(),
    pool_url: $("planPool").value.trim(),
    worker: $("planWorker").value.trim(),
    wallet: { primary: $("planWallet").value.trim(), secondary: $("planWallet2").value.trim(), access_token: $("planToken").value.trim() },
  };
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(planRig.id) + "/plan", { plan });
  } catch (e) { $("planError").textContent = e.message; return; }
  closePlan();
  toast("Sent. The rig starts mining within a few seconds.");
  await refresh();
  });
});

// Power limit
let powerRig = null;
function openPower(r) {
  powerRig = r;
  $("powerError").textContent = "";
  $("powerGpu").replaceChildren(...r.gpus.map((g) => h("option", { value: g.index }, "GPU " + g.index + " — " + g.name + " (now " + Math.round(g.power_limit_w) + " W)")));
  const g = r.gpus[0];
  $("powerWatts").value = g ? Math.round(g.power_limit_w) : "";
  $("dlgPower").showModal();
}
$("powerCancel").addEventListener("click", () => $("dlgPower").close());
$("powerGpu").addEventListener("change", () => {
  const g = powerRig && powerRig.gpus.find((x) => String(x.index) === $("powerGpu").value);
  if (g) $("powerWatts").value = Math.round(g.power_limit_w);
});
$("powerForm").addEventListener("submit", (ev) => {
  ev.preventDefault();
  busy(ev.submitter || $("powerForm").querySelector("button[type=submit]"), async () => {
  $("powerError").textContent = "";
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(powerRig.id) + "/power", { gpu_index: Number($("powerGpu").value), watts: Number($("powerWatts").value) });
  } catch (e) { $("powerError").textContent = e.message; return; }
  $("dlgPower").close();
  toast("Sent to the rig.");
  await refresh();
  });
});

// Rename
let renameRig = null;
function openRename(r) {
  renameRig = r;
  $("renameError").textContent = "";
  $("renameInput").value = r.name;
  $("dlgRename").showModal();
  $("renameInput").select();
}
$("renameCancel").addEventListener("click", () => $("dlgRename").close());
$("renameForm").addEventListener("submit", (ev) => {
  ev.preventDefault();
  busy(ev.submitter || $("renameForm").querySelector("button[type=submit]"), async () => {
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(renameRig.id) + "/rename", { name: $("renameInput").value });
  } catch (e) { $("renameError").textContent = e.message; return; }
  $("dlgRename").close();
  await refresh();
  });
});

start();
