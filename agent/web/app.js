"use strict";

const TOKEN_KEY = "fleet-agent-token";
const $ = (id) => document.getElementById(id);

// What `fleet-agent token` prints is 43 characters of A-Z a-z 0-9 - _ . A
// pasted token with anything else in it (a "smart" quote, a trailing ellipsis)
// can never be right, and the browser refuses to send it as a header at all.
const TOKEN_RE = /^[A-Za-z0-9_-]{32,128}$/;

let pollTimers = [];

function stopPolling() {
  pollTimers.forEach(clearInterval);
  pollTimers = [];
}

function showLogin(message) {
  stopPolling();
  $("app").classList.add("hidden");
  $("login").classList.remove("hidden");
  $("loginError").textContent = message || "";
  $("tokenInput").focus();
}

// Leave nothing sensitive in the hidden page: the wallet and access token
// fields, the rendered command and the tables.
function clearApp() {
  for (const id of ["algo", "poolUrl", "worker", "walletPrimary", "walletSecondary", "accessToken"]) $(id).value = "";
  $("result").textContent = "—";
  $("minerHint").textContent = "";
  $("minerSelect").replaceChildren();
  document.querySelector("#gpuTable tbody").replaceChildren();
  document.querySelector("#runningTable tbody").replaceChildren();
  profiles = [];
}

function signOut() {
  localStorage.removeItem(TOKEN_KEY);
  clearApp();
  showLogin("");
}

// api() sends the token on every call and goes back to the sign-in form on 401.
async function api(url, opts = {}) {
  const headers = { Authorization: "Bearer " + (localStorage.getItem(TOKEN_KEY) || "") };
  if (opts.body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(url, { ...opts, headers });
  const text = await r.text();
  let body;
  try { body = JSON.parse(text); } catch { body = text; }
  if (r.status === 401) {
    localStorage.removeItem(TOKEN_KEY);
    clearApp();
    showLogin("That token was not accepted. Run `fleet-agent token` on the rig to get the current one.");
    throw new Error("unauthorized");
  }
  if (!r.ok) {
    const msg = body && typeof body === "object" && body.error ? body.error : (typeof body === "string" ? body : JSON.stringify(body));
    throw new Error(msg);
  }
  return body;
}

function post(url, payload) {
  return api(url, { method: "POST", body: JSON.stringify(payload) });
}

function cell(tr, value) {
  const td = document.createElement("td");
  td.textContent = value;
  tr.appendChild(td);
  return td;
}

function walletPayload() {
  return {
    primary: $("walletPrimary").value,
    secondary: $("walletSecondary").value,
    access_token: $("accessToken").value,
  };
}

function sheetPayload() {
  return {
    miner: $("minerSelect").value,
    algo: $("algo").value,
    pool_url: $("poolUrl").value,
    worker: $("worker").value,
    wallet: walletPayload(),
  };
}

async function refreshGPUs() {
  let s;
  try { s = await api("/status"); } catch { return; /* no NVIDIA GPU here, or signed out */ }
  const tbody = document.querySelector("#gpuTable tbody");
  tbody.replaceChildren();
  for (const g of (s.gpus || [])) {
    const tr = document.createElement("tr");
    cell(tr, g.index);
    cell(tr, g.name);
    cell(tr, g.temp_c);
    cell(tr, g.power_w.toFixed(1));
    cell(tr, g.power_limit_w);
    cell(tr, g.clock_mhz);
    cell(tr, g.mem_clock_mhz);
    cell(tr, g.util_pct);
    tbody.appendChild(tr);
  }
}

let profiles = [];

function describeMiner() {
  const p = profiles.find((x) => x.id === $("minerSelect").value);
  const hint = $("minerHint");
  hint.classList.toggle("warn", !!p && !p.installed);
  if (!p) { hint.textContent = ""; return; }
  const what = p.invocation === "cli_args" ? "miner program" : "config file";
  hint.textContent = p.installed
    ? "Found " + what + ": " + p.target
    : "Not installed yet. Put the " + what + " at " + p.target;
}

async function refreshProfiles() {
  profiles = await api("/profiles");
  const sel = $("minerSelect");
  const previous = sel.value;
  sel.replaceChildren();
  for (const p of profiles) {
    const opt = document.createElement("option");
    opt.value = p.id;
    opt.textContent = p.display_name + " (" + p.invocation + ")";
    sel.appendChild(opt);
  }
  if (previous) sel.value = previous;
  describeMiner();
}

async function renderSheet() {
  try { $("result").textContent = JSON.stringify(await post("/flightsheet/render", sheetPayload()), null, 2); }
  catch (e) { $("result").textContent = "ERROR: " + e.message; }
}

async function applySheet() {
  try { $("result").textContent = JSON.stringify(await post("/flightsheet/apply", sheetPayload()), null, 2); }
  catch (e) { $("result").textContent = "ERROR: " + e.message; }
  refreshRunning();
  refreshProfiles();
}

async function stopMiner(miner) {
  try { await post("/flightsheet/stop", { miner }); }
  catch (e) { $("result").textContent = "ERROR: " + e.message; }
  refreshRunning();
}

async function refreshRunning() {
  let list;
  try { list = await api("/flightsheet/running"); } catch { return; }
  const tbody = document.querySelector("#runningTable tbody");
  tbody.replaceChildren();
  for (const rm of (list || [])) {
    const tr = document.createElement("tr");
    cell(tr, rm.miner);
    cell(tr, rm.pid || "-");
    cell(tr, rm.planned ? "waiting to start again" : rm.alive);
    const td = document.createElement("td");
    const btn = document.createElement("button");
    btn.type = "button";
    btn.textContent = "stop";
    btn.addEventListener("click", () => stopMiner(rm.miner));
    td.appendChild(btn);
    tr.appendChild(td);
    tbody.appendChild(tr);
  }
}

async function showApp() {
  stopPolling();
  $("login").classList.add("hidden");
  $("app").classList.remove("hidden");
  try {
    await refreshProfiles();
  } catch (e) {
    if (e.message !== "unauthorized") showLogin("Could not load the agent: " + e.message);
    return; // a 401 has already shown the sign-in form
  }
  refreshGPUs();
  refreshRunning();
  pollTimers = [setInterval(refreshGPUs, 5000), setInterval(refreshRunning, 5000)];
}

// Check a pasted token before keeping it, so a typo never leaves a bad token
// stored and a half-working page behind.
async function signIn(tok) {
  if (!TOKEN_RE.test(tok)) {
    showLogin("That does not look like an access token. Run `fleet-agent token` and paste exactly what it prints.");
    return;
  }
  let r;
  try {
    r = await fetch("/profiles", { headers: { Authorization: "Bearer " + tok } });
  } catch (e) {
    showLogin("Could not reach the agent: " + e.message);
    return;
  }
  if (r.status === 401) {
    showLogin("That token was not accepted. Run `fleet-agent token` on the rig to get the current one.");
    return;
  }
  if (!r.ok) {
    showLogin("The agent answered " + r.status + " " + r.statusText);
    return;
  }
  localStorage.setItem(TOKEN_KEY, tok);
  showApp();
}

document.addEventListener("DOMContentLoaded", () => {
  $("loginForm").addEventListener("submit", (e) => {
    e.preventDefault();
    const tok = $("tokenInput").value.trim();
    $("tokenInput").value = "";
    signIn(tok);
  });
  $("signOut").addEventListener("click", signOut);
  $("minerSelect").addEventListener("change", describeMiner);
  $("renderBtn").addEventListener("click", renderSheet);
  $("applyBtn").addEventListener("click", applySheet);

  if (localStorage.getItem(TOKEN_KEY)) showApp();
  else showLogin("");
});
