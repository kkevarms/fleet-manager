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
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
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
let current = null; // latest /api/state
let profiles = [];
const openDetails = new Set(); // rig ids whose GPU table is open

function show(name) {
  for (const s of ["loading", "setup", "login", "dash"]) $("screen-" + s).classList.toggle("hidden", s !== name);
  $("signOut").classList.toggle("hidden", name !== "dash");
  if (name !== "dash") stopPolling();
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
  current = null;
  profiles = [];
  openDetails.clear();
  for (const d of document.querySelectorAll("dialog")) if (d.open) d.close();
  for (const i of document.querySelectorAll("input")) i.value = "";
  $("rigs").replaceChildren();
  $("newRigs").replaceChildren();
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
  try {
    profiles = await api("GET", "/api/profiles");
  } catch (e) { if (e.status !== 401) banner(e.message); }
  await refresh();
  stopPolling();
  pollTimer = setInterval(refresh, 3000);
}

async function refresh() {
  try {
    const s = await api("GET", "/api/state");
    banner("");
    render(s);
  } catch (e) {
    if (e.status !== 401) banner(e.message);
  }
}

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
  $("newRigs").replaceChildren(...pending.map(newRigCard));
  $("rigs").replaceChildren(...accepted.map(rigCard));
  $("rigsTitle").classList.toggle("hidden", accepted.length === 0);
  $("empty").classList.toggle("hidden", s.rigs.length !== 0);
}

function newRigCard(r) {
  const who = r.host.hostname || "A computer";
  const where = [r.host.os && r.host.arch ? r.host.os + " " + r.host.arch : "", r.remote ? "from " + r.remote : ""].filter(Boolean).join(" · ");
  return h("div", { class: "card joiner" },
    h("p", {}, h("strong", {}, who), " wants to join your fleet.", where ? h("br") : null, where ? h("span", { class: "muted" }, where) : null),
    h("div", { class: "buttons" },
      h("button", { type: "button", class: "quiet", onclick: () => confirmRemove(r, "Reject this rig?", "It will be forgotten and its key stops working.") }, "Reject"),
      h("button", { type: "button", class: "primary", onclick: () => act(r, "accept", null, "Accepted. It is part of your fleet now.") }, "Accept"),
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
    ? h("div", { class: "plan" }, "Plan: ", h("strong", {}, r.plan.miner), " on ", r.plan.algo, " at ", r.plan.pool_url)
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
      h("button", { type: "button", class: "primary", onclick: () => openPlan(r) }, r.plan ? "Change mining" : "Set up mining"),
      h("button", { type: "button", onclick: () => act(r, "stop", {}, "Stop sent. The rig stops within a few seconds.") }, "Stop mining"),
      h("button", { type: "button", onclick: () => openPower(r), disabled: r.gpus.length === 0 }, "Power limit"),
      h("button", { type: "button", class: "quiet", onclick: () => openRename(r) }, "Rename"),
      h("button", { type: "button", class: "quiet", onclick: () => confirmRemove(r, "Remove " + r.name + "?", "The rig is forgotten and can no longer talk to the hub. Miners already running on it keep running until you stop them there.") }, "Remove")),
    gpuTable);
}

function stat(value, label) {
  return h("div", { class: "stat" }, h("b", {}, value), h("span", {}, label));
}

function commandLine(c) {
  const state = { queued: "waiting for the rig", sent: "sent to the rig", ok: "done", failed: "failed" }[c.state] || c.state;
  return c.title + " — " + state + (c.detail && c.state === "failed" ? ": " + c.detail : "");
}

// act() runs a rig action and refreshes. All errors surface as a banner/toast.
async function act(r, action, body, doneMessage) {
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(r.id) + "/" + action, body === null ? undefined : body);
    if (doneMessage) toast(doneMessage);
  } catch (e) { if (e.status !== 401) toast(e.message); }
  await refresh();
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
$("addRig").addEventListener("click", () => {
  $("addStep1").classList.remove("hidden");
  $("addStep2").classList.add("hidden");
  $("addError").textContent = "";
  $("addCommand").value = "";
  $("dlgAdd").showModal();
});
$("dlgAdd").addEventListener("close", () => { $("addCommand").value = ""; });
$("addMake").addEventListener("click", async () => {
  $("addError").textContent = "";
  try {
    const r = await api("POST", "/api/enrollments", { uses: Number($("addUses").value), minutes: 60 });
    $("addCommand").value = r.command;
    $("addExpiry").textContent = "This code works for one hour, for up to " + r.uses + (r.uses === 1 ? " rig." : " rigs.");
    $("addStep1").classList.add("hidden");
    $("addStep2").classList.remove("hidden");
    $("addCommand").focus();
    $("addCommand").select();
  } catch (e) { $("addError").textContent = e.message; }
});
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
$("planForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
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
$("powerForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  $("powerError").textContent = "";
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(powerRig.id) + "/power", { gpu_index: Number($("powerGpu").value), watts: Number($("powerWatts").value) });
  } catch (e) { $("powerError").textContent = e.message; return; }
  $("dlgPower").close();
  toast("Sent to the rig.");
  await refresh();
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
$("renameForm").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  try {
    await api("POST", "/api/rigs/" + encodeURIComponent(renameRig.id) + "/rename", { name: $("renameInput").value });
  } catch (e) { $("renameError").textContent = e.message; return; }
  $("dlgRename").close();
  await refresh();
});

start();
