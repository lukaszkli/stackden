"use strict";

const $ = (id) => document.getElementById(id);
const busy = new Map(); // den name -> what is happening to it
let state = null;

// el creates an element. Text always goes through textContent, because names of
// services and directories come from other people's projects.
function el(tag, props = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(props)) {
    if (key === "class") node.className = value;
    else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
    else node.setAttribute(key, value);
  }
  node.append(...children.filter((c) => c !== null && c !== ""));
  return node;
}

function size(bytes) {
  if (bytes >= 10 * 2 ** 30) return `${Math.floor(bytes / 2 ** 30)} GB`;
  if (bytes >= 2 ** 30) return `${(bytes / 2 ** 30).toFixed(1)} GB`;
  return `${Math.round(bytes / 2 ** 20)} MB`;
}

function notice(text) {
  $("notice").textContent = text;
  $("notice").hidden = !text;
}

async function act(name, action, doing) {
  busy.set(name, doing);
  notice("");
  render();
  try {
    const res = await fetch(`/api/${action}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ den: name }),
    });
    if (!res.ok) notice((await res.json()).error);
  } catch {
    notice("The dashboard did not answer. Check it with: stackden doctor");
  }
  busy.delete(name);
  render();
}

function serviceState(s) {
  if (s.health) return s.health;
  const code = s.state === "exited" && /^Exited \((\d+)\)/.exec(s.status);
  return code ? `exited (${code[1]})` : s.state;
}

function isBad(s) {
  const text = serviceState(s);
  return ["unhealthy", "restarting", "dead"].includes(text) || (text.startsWith("exited") && text !== "exited (0)");
}

function address(port) {
  if (!port || !port.url) return "";
  if (!/^https?:/.test(port.url)) return el("span", { class: "address" }, port.url);
  return el("a", { href: port.url, target: "_blank", rel: "noopener" }, port.url.replace(/^https?:\/\//, ""));
}

function rows(den) {
  const out = [];
  const add = (name, stateText, bad, ports, container) => {
    (ports.length ? ports : [null]).forEach((port, i) => {
      out.push(el("tr", {},
        el("td", {}, i ? "" : name),
        el("td", { class: bad ? "bad" : "" }, i ? "" : stateText),
        el("td", {}, address(port)),
        el("td", { class: "port" }, port ? String(port.port) : ""),
        el("td", {}, i || !container ? "" : el("button", {
          class: "quiet", type: "button", "data-key": `logs ${den.name} ${container}`, "aria-label": `Log of ${name}`,
          onclick: () => showLogs(den.name, name, container),
        }, "Log")),
      ));
    });
  };
  for (const s of den.services) add(s.name, serviceState(s), isBad(s), s.ports || [], s.container);
  for (const p of den.processes) add(p.name, "process", false, [p.port], "");
  return out;
}

function facts(den) {
  const up = den.services.filter((s) => s.state === "running").length;
  return [
    busy.get(den.name) || den.state,
    den.branch && `branch ${den.branch}`,
    den.services.length ? `${up} of ${den.services.length} up` : "",
    den.state === "running" && den.memory ? size(den.memory) : "",
  ].filter(Boolean).join(", ");
}

function notes(den, active) {
  const out = [];
  const ports = [...den.services.flatMap((s) => s.ports || []), ...den.processes.map((p) => p.port)];
  if (den.state === "restarting") out.push(`This den keeps restarting. Its log: stackden logs --den ${den.name}`);
  if (den.state === "running" && den.services.length === 0) out.push("No containers yet. In the project, run: stackden up");
  if (den.state === "running" && den.services.length && !den.services.some((s) => s.state === "running")) {
    out.push("The stack is down. In the project, run: stackden up");
  }
  if (active) for (const p of ports) if (p.busy) out.push(`${p.busy}. The address above works.`);
  for (const j of den.jobs) if (j.state === "running") out.push(`Job ${j.name} is running: ${j.command}`);
  if (den.outdated) out.push("Runs an older image. When convenient: stackden upgrade");
  return out;
}

function section(den) {
  const active = state.active === den.name;
  const working = busy.has(den.name);
  // A disabled button would lose the keyboard focus, so a busy one only ignores
  // clicks. Stop and Start share a key: one takes the other's place.
  const button = (label, action, doing) => el("button", {
    type: "button", "data-key": `${action === "use" ? "use" : "power"} ${den.name}`, "aria-disabled": String(working),
    onclick: () => { if (!busy.has(den.name)) act(den.name, action, doing); },
  }, label);
  const actions = el("div", { class: "actions" });
  if (den.state === "running") {
    actions.append(active ? el("span", { class: "facts" }, "Has the original ports") : button("Use original ports", "use", "switching ports"));
    actions.append(button("Stop", "stop", "stopping"));
  } else if (den.state === "stopped") {
    actions.append(button("Start", "start", "starting"));
  }
  const list = rows(den);
  return el("section", { class: "den", "aria-label": den.name },
    el("div", { class: "den-head" },
      el("h2", {}, den.name),
      el("span", { class: den.state === "restarting" ? "bad" : "facts" }, facts(den)),
      actions),
    el("p", { class: "dir" }, el("code", {}, den.dir)),
    list.length ? el("table", {},
      el("thead", {}, el("tr", {}, ...["Service", "State", "Open", "Port in den", ""].map((t) => el("th", { scope: "col" }, t)))),
      el("tbody", {}, ...list)) : null,
    ...notes(den, active).map((t) => el("p", { class: "note" }, t)));
}

// Redrawing between pressing and releasing the mouse button would swallow the click.
let pressed = false;
let due = false;
addEventListener("pointerdown", () => { pressed = true; });
for (const end of ["pointerup", "pointercancel"]) {
  addEventListener(end, () => setTimeout(() => {
    pressed = false;
    if (due) render();
  }));
}

function render() {
  due = pressed;
  if (!state || pressed) return;
  const focused = document.activeElement?.dataset?.key;
  const dens = state.dens.length ? state.dens.map(section) : [el("div", { class: "empty" },
    el("p", {}, "No dens yet."),
    el("p", {}, "In a project with a compose file, run ", el("code", {}, "stackden up"), "."))];
  // What did not change stays in place, together with selected text.
  const old = [...$("dens").children];
  dens.forEach((node, i) => {
    if (!old[i]) $("dens").append(node);
    else if (!old[i].isEqualNode(node)) old[i].replaceWith(node);
  });
  old.slice(dens.length).forEach((node) => node.remove());
  if (focused && document.activeElement?.dataset?.key !== focused) {
    for (const b of document.querySelectorAll("[data-key]")) if (b.dataset.key === focused) b.focus();
  }
  const disk = state.disk;
  $("disk").textContent = disk ? `${size(disk.free)} free on the ${disk.name}` : "";
  $("disk").className = disk && disk.free < 10 * 2 ** 30 ? "warn" : "";
}

let logsTimer = 0;
let logsRun = 0; // tells an answer for a window that was closed since

async function showLogs(den, service, container) {
  const run = ++logsRun;
  const box = $("logs-text");
  $("logs-title").textContent = `${den}: ${service}`;
  box.textContent = "";
  if (!$("logs").open) $("logs").showModal();
  const load = async () => {
    try {
      const res = await fetch(`/api/logs?${new URLSearchParams({ den, container, tail: 500 })}`);
      const text = res.ok ? await res.text() : (await res.json()).error;
      if (run !== logsRun) return;
      const atEnd = box.scrollHeight - box.scrollTop - box.clientHeight < 40;
      if (text !== box.textContent) box.textContent = text || "The log is empty.";
      if (atEnd) box.scrollTop = box.scrollHeight;
    } catch { /* the next round tries again */ }
  };
  clearInterval(logsTimer);
  await load();
  if (run !== logsRun) return;
  box.scrollTop = box.scrollHeight;
  logsTimer = setInterval(load, 2000);
}

$("logs").addEventListener("close", () => {
  logsRun++;
  clearInterval(logsTimer);
});
$("logs-close").addEventListener("click", () => $("logs").close());

let events = null;

function connect() {
  events = new EventSource("/api/events");
  events.onmessage = (e) => {
    if ($("notice").dataset.lost) { notice(""); delete $("notice").dataset.lost; }
    state = JSON.parse(e.data);
    render();
  };
  events.onerror = () => {
    notice("Lost the connection to the dashboard. Trying again.");
    $("notice").dataset.lost = "1";
  };
}

// Browsers allow six connections to one address, and each open page would hold
// one. Pages in the background give theirs back.
document.addEventListener("visibilitychange", () => {
  events?.close();
  events = null;
  if (!document.hidden) connect();
});
if (!document.hidden) connect();
