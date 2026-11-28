// agent-comp watch UI. Every request goes to /api/, which acctl ui proxies to
// acd with the API key. Screenshots use observe=1, so watching never wakes a
// paused sandbox or keeps one awake. Text from the API is set with
// textContent only: sandbox metadata is caller-controlled.

const LIST_EVERY_MS = 2000;
const GRID_FPS = 1;
const DETAIL_FPS = 2;

const $view = document.getElementById("view");
const $crumb = document.getElementById("crumb");
const $status = document.getElementById("status");

function el(tag, attrs = {}, ...children) {
  const n = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === "class") n.className = v;
    else n.setAttribute(k, v);
  }
  for (const c of children) n.append(c);
  return n;
}

function setStatus(text, bad = false) {
  $status.textContent = text;
  $status.classList.toggle("bad", bad);
}

class APIError extends Error {
  constructor(status, code, message) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function api(path, opts = {}) {
  const r = await fetch("/api" + path, { credentials: "same-origin", ...opts });
  if (!r.ok) {
    let code = "error", message = r.statusText;
    try {
      const b = await r.json();
      code = b.error?.code ?? code;
      message = b.error?.message ?? message;
    } catch { /* not JSON */ }
    throw new APIError(r.status, code, message);
  }
  return r;
}

async function postJSON(path, body) {
  return api(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body ?? {}),
  });
}

// confirmButton needs a second click within 3 s, instead of a dialog.
function confirmButton(label, confirmLabel, onConfirm) {
  const btn = el("button", { type: "button", class: "btn" }, label);
  let armed = null;
  btn.addEventListener("click", async () => {
    if (!armed) {
      btn.textContent = confirmLabel;
      btn.classList.add("danger");
      armed = setTimeout(() => {
        armed = null;
        btn.textContent = label;
        btn.classList.remove("danger");
      }, 3000);
      return;
    }
    clearTimeout(armed);
    armed = null;
    btn.disabled = true;
    try { await onConfirm(); } finally { btn.disabled = false; btn.textContent = label; btn.classList.remove("danger"); }
  });
  return btn;
}

function ago(iso) {
  const s = Math.round((Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 60) return `${Math.max(s, 0)}s ago`;
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  return `${Math.round(s / 3600)}h ago`;
}

function until(iso) {
  const s = Math.round((new Date(iso).getTime() - Date.now()) / 1000);
  if (s <= 0) return "expired";
  if (s < 3600) return `in ${Math.round(s / 60)}m`;
  return `in ${(s / 3600).toFixed(1)}h`;
}

function fmtBytes(n) {
  if (!n) return "0 B";
  if (n < 1024) return `${n} B`;
  if (n < 1 << 20) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / (1 << 20)).toFixed(1)} MiB`;
}

function fmtMs(ms) {
  if (ms == null) return "";
  return ms < 1000 ? `${ms} ms` : `${(ms / 1000).toFixed(1)} s`;
}

// summarize describes an event in one line: [label, text].
function summarize(e) {
  switch (e.kind) {
    case "exec":
      return ["run", e.command + (e.cwd ? `  (in ${e.cwd})` : "")];
    case "exec_exit":
      return ["exit", exitText(e)];
    case "file_write":
      return ["write", `${e.path} (${fmtBytes(e.size)})`];
    case "file_read":
      return ["read", `${e.path} (${fmtBytes(e.size)})`];
    case "computer": {
      let t = e.action.replaceAll("_", " ");
      if (e.start_coordinate) t += ` from ${e.start_coordinate.join(",")}`;
      if (e.coordinate) t += ` ${e.action === "zoom" || e.action === "screenshot" ? "region " : "at "}${e.coordinate.join(",")}`;
      if (e.text) t += ` “${e.text.replaceAll("\n", "⏎").replaceAll("\t", "⇥")}”`;
      else if (e.text_len) t += ` (${e.text_len} characters, redacted)`;
      return ["screen", t];
    }
    case "lifecycle":
    case "control":
      return [e.kind === "control" ? "control" : "state", e.state + (e.reason ? `: ${e.reason}` : "")];
    default:
      return [e.kind, ""];
  }
}

function exitText(e) {
  if (e.error) return `error: ${e.error}`;
  let t = e.timed_out ? "timed out" : e.signal ? `killed (signal ${e.signal})` : `exit ${e.exit_code}`;
  t += ` · ${fmtMs(e.duration_ms)}`;
  if (e.stdout_bytes || e.stderr_bytes) t += ` · ${fmtBytes(e.stdout_bytes)} out, ${fmtBytes(e.stderr_bytes)} err`;
  return t;
}

// Feed keeps an <img> showing a sandbox's screen at a fixed rate. It waits
// for each frame before asking for the next, pauses while the tab is hidden
// and keeps the last frame when the sandbox is not running.
class Feed {
  constructor(id, img, note, { fps, quality }) {
    this.id = id;
    this.img = img;
    this.note = note;
    this.interval = 1000 / fps;
    this.quality = quality;
    this.url = null;
    this.timer = null;
    this.stopped = false;
    this.running = true;
  }

  start() { this.tick(); }

  setRunning(running) {
    const was = this.running;
    this.running = running;
    if (running && !was) this.schedule(0);
  }

  stop() {
    this.stopped = true;
    clearTimeout(this.timer);
    if (this.url) URL.revokeObjectURL(this.url);
  }

  schedule(ms) {
    clearTimeout(this.timer);
    if (!this.stopped) this.timer = setTimeout(() => this.tick(), ms);
  }

  async tick() {
    if (this.stopped) return;
    if (document.hidden || !this.running) {
      this.schedule(this.interval);
      return;
    }
    const started = performance.now();
    try {
      const r = await api(`/sandboxes/${encodeURIComponent(this.id)}/screenshot?observe=1&format=jpeg&quality=${this.quality}`);
      const blob = await r.blob();
      if (this.stopped) return;
      const url = URL.createObjectURL(blob);
      this.img.src = url;
      this.img.hidden = false;
      if (this.url) URL.revokeObjectURL(this.url);
      this.url = url;
      this.note.textContent = "";
      this.note.hidden = true;
    } catch (e) {
      this.note.hidden = false;
      if (e.status === 409) this.note.textContent = "paused";
      else if (e.status === 503) this.note.textContent = "screen starting";
      else this.note.textContent = e.message || "no screen";
    }
    this.schedule(Math.max(0, this.interval - (performance.now() - started)));
  }
}

let teardown = () => {};

function route() {
  teardown();
  const m = location.hash.match(/^#\/sb\/([\w-]+)$/);
  if (m) showDetail(m[1]);
  else showGrid();
}

// ---- Grid -------------------------------------------------------------------

function showGrid() {
  $crumb.textContent = "";
  $view.replaceChildren();
  const grid = el("div", { class: "grid" });
  const empty = el("p", { class: "empty", hidden: "" },
    "No computers yet. Create one above: a desktop has a screen and a browser, a headless one is a plain Linux shell.");
  const newDesktop = el("button", { type: "button", class: "btn on" }, "New desktop computer");
  const newHeadless = el("button", { type: "button", class: "btn" }, "New headless computer");
  const createState = el("span", { class: "live-state" });
  async function create(image) {
    newDesktop.disabled = newHeadless.disabled = true;
    createState.textContent = `Creating a ${image} computer…`;
    try {
      const r = await postJSON("/sandboxes", { image });
      const sb = await r.json();
      location.hash = `#/sb/${sb.id}`;
    } catch (e) {
      createState.textContent = `Could not create: ${e.message}`;
    } finally {
      newDesktop.disabled = newHeadless.disabled = false;
    }
  }
  newDesktop.addEventListener("click", () => create("desktop"));
  newHeadless.addEventListener("click", () => create("base"));
  $view.append(el("div", { class: "toolbar spaced" }, newDesktop, newHeadless, createState), empty, grid);

  const cards = new Map(); // id -> { node, feed, update }
  let timer = null;
  let stopped = false;

  async function refresh() {
    try {
      const r = await api("/sandboxes");
      const { sandboxes } = await r.json();
      if (stopped) return;
      setStatus(`${sandboxes.length} sandbox${sandboxes.length === 1 ? "" : "es"} · updated ${new Date().toLocaleTimeString()}`);
      sandboxes.sort((a, b) => b.created_at.localeCompare(a.created_at));
      const seen = new Set();
      for (const sb of sandboxes) {
        seen.add(sb.id);
        let c = cards.get(sb.id);
        if (!c) {
          c = card(sb);
          cards.set(sb.id, c);
        }
        c.update(sb);
        grid.append(c.node); // keeps the sort order
      }
      for (const [id, c] of cards) {
        if (!seen.has(id)) {
          c.feed?.stop();
          c.node.remove();
          cards.delete(id);
        }
      }
      empty.hidden = sandboxes.length > 0;
    } catch (e) {
      if (!stopped) setStatus(`acd: ${e.message}`, true);
    }
    if (!stopped) timer = setTimeout(refresh, LIST_EVERY_MS);
  }

  teardown = () => {
    stopped = true;
    clearTimeout(timer);
    for (const c of cards.values()) c.feed?.stop();
  };
  refresh();
}

function card(sb) {
  const img = el("img", { alt: `Screen of ${sb.id}`, hidden: "" });
  const note = el("span", { class: "overlay", hidden: "" });
  const thumb = el("div", { class: "thumb" });
  const id = el("span", { class: "id" }, sb.id);
  const pill = el("span", { class: "pill" });
  const sub = el("div", { class: "sub" });
  const last = el("div", { class: "last" });
  const node = el("a", { class: "card", href: `#/sb/${sb.id}` },
    thumb, el("div", { class: "meta" }, el("div", { class: "row" }, id, pill), sub, last));

  let feed = null;
  if (sb.display) {
    thumb.append(img, note);
    feed = new Feed(sb.id, img, note, { fps: GRID_FPS, quality: 50 });
    feed.start();
  } else {
    thumb.append("no screen (headless)");
  }
  return {
    node,
    feed,
    update(s) {
      pill.textContent = s.human_control ? "person in control" : s.state;
      pill.className = `pill state-${s.human_control ? "control" : s.state}`;
      sub.textContent = `${s.image} · ${s.vcpu} vCPU · ${s.memory_mib} MiB · started ${ago(s.created_at)} · expires ${until(s.expires_at)}`;
      if (s.last_activity) {
        const [label, text] = summarize(s.last_activity);
        last.textContent = `${ago(s.last_activity.time)} · ${label} ${text}`;
      } else {
        last.textContent = "";
      }
      feed?.setRunning(s.state === "running");
    },
  };
}

// ---- Detail -----------------------------------------------------------------

function showDetail(id) {
  $crumb.textContent = id;
  const img = el("img", { alt: `Screen of ${id}`, hidden: "" });
  const note = el("span", { class: "overlay", hidden: "" });
  const screen = el("div", { class: "screen" });
  const dl = el("dl");
  const del = confirmButton("Delete computer", "Click again to delete", async () => {
    try {
      await api(`/sandboxes/${encodeURIComponent(id)}`, { method: "DELETE" });
      location.hash = "#/";
    } catch (e) {
      setStatus(`delete failed: ${e.message}`, true);
    }
  });
  const info = el("section", { class: "panel" }, el("h2", {}, "Sandbox"), dl, el("div", { class: "toolbar spaced-top" }, del));

  const cmd = el("input", { type: "text", class: "cmd", placeholder: "Run a command, e.g. uname -a && python3 --version", "aria-label": "Command" });
  const runBtn = el("button", { type: "submit", class: "btn" }, "Run");
  const out = el("pre", { class: "out", hidden: "" });
  const form = el("form", { class: "cmdline" }, cmd, runBtn);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const command = cmd.value.trim();
    if (!command) return;
    runBtn.disabled = true;
    out.hidden = false;
    out.className = "out";
    out.textContent = `$ ${command}\n…`;
    try {
      const r = await postJSON(`/sandboxes/${encodeURIComponent(id)}/exec`, { command, timeout_seconds: 90 });
      const res = await r.json();
      let text = `$ ${command}\n${res.stdout}${res.stderr}`;
      if (res.stdout_truncated || res.stderr_truncated) text += "\n(output truncated)";
      text += `\n[exit ${res.timed_out ? "timed out" : res.exit_code} · ${fmtMs(res.duration_ms)}]`;
      out.textContent = text;
      out.classList.toggle("bad", res.exit_code !== 0);
    } catch (e) {
      out.textContent = `$ ${command}\nerror: ${e.message}`;
      out.classList.add("bad");
    } finally {
      runBtn.disabled = false;
    }
  });
  const terminal = el("section", { class: "panel" }, el("h2", {}, "Command"), form, out);
  const marker = el("div", { class: "marker", hidden: "" });
  const stage = el("div", { class: "stage" }, img, marker);
  const timeline = new Timeline(id, (e) => showMarker(e));
  const activity = el("section", { class: "panel timeline" }, el("h2", {}, "Activity"), timeline.node);

  const liveBtn = el("button", { type: "button", class: "btn", disabled: "" }, "Live");
  const controlBtn = el("button", { type: "button", class: "btn", disabled: "" }, "Take control");
  const liveState = el("span", { class: "live-state" });
  const toolbar = el("div", { class: "toolbar" }, liveBtn, controlBtn, liveState);
  const banner = el("div", { class: "banner", hidden: "" },
    "You are controlling this computer. The agent's clicks and typing are paused until you release it.");
  const liveBox = el("div", { class: "live", hidden: "" });
  screen.append(liveBox);
  $view.replaceChildren(el("div", { class: "detail" },
    el("div", { class: "main" }, toolbar, banner, screen),
    el("div", { class: "side" }, info, terminal, activity)));

  let feed = null;
  let timer = null;
  let stopped = false;
  let display = null;
  let markerTimer = null;
  let live = null; // LiveView while Live is on
  let othersControl = false;

  function liveChanged(text, kind) {
    liveState.textContent = text;
    liveState.dataset.kind = kind;
    const controlling = live?.controlling ?? false;
    banner.hidden = !controlling;
    controlBtn.textContent = controlling ? "Release control" : "Take control";
    controlBtn.classList.toggle("danger", controlling);
    controlBtn.disabled = !display || (!controlling && othersControl);
  }

  async function setLive(on) {
    if (on && !live) {
      liveBtn.disabled = true;
      try {
        const { LiveView } = await import("/live.js");
        if (stopped) return;
        live = new LiveView(id, liveBox, liveChanged);
        live.connect();
      } catch (e) {
        liveState.textContent = `Live view unavailable: ${e.message}`;
        liveBtn.disabled = false;
        return;
      }
      stage.hidden = true;
      liveBox.hidden = false;
      feed?.setRunning(false);
      liveBtn.disabled = false;
    } else if (!on && live) {
      live.close();
      live = null;
      liveBox.replaceChildren();
      liveBox.hidden = true;
      stage.hidden = false;
      liveChanged("", "off");
    }
    liveBtn.classList.toggle("on", Boolean(live));
    liveBtn.setAttribute("aria-pressed", String(Boolean(live)));
  }

  liveBtn.addEventListener("click", () => setLive(!live));
  controlBtn.addEventListener("click", async () => {
    controlBtn.disabled = true;
    try {
      if (live?.controlling) {
        await live.releaseControl();
      } else {
        await setLive(true);
        await live.takeControl();
      }
    } catch (e) {
      liveState.textContent = `Could not take control: ${e.message}`;
    }
    liveChanged(liveState.textContent, liveState.dataset.kind ?? "off");
  });
  const onUnload = () => live?.close();
  window.addEventListener("pagehide", onUnload);

  // showMarker points at where a screen action happened.
  function showMarker(e) {
    const c = e.coordinate;
    if (!display || !c || e.kind !== "computer" || e.action === "zoom" || e.action === "screenshot") return;
    marker.style.left = `${(c[0] / display.width) * 100}%`;
    marker.style.top = `${(c[1] / display.height) * 100}%`;
    marker.hidden = false;
    marker.classList.remove("pulse");
    void marker.offsetWidth; // restart the animation
    marker.classList.add("pulse");
    clearTimeout(markerTimer);
    markerTimer = setTimeout(() => { marker.hidden = true; }, 2500);
  }

  function fill(sb) {
    const rows = [
      ["State", sb.state + (sb.stop_reason ? ` (${sb.stop_reason})` : "")],
      ["Image", sb.image],
      ["Shape", `${sb.vcpu} vCPU · ${sb.memory_mib} MiB · ${sb.disk_mib} MiB disk`],
      ["Screen", sb.display ? `${sb.display.width}×${sb.display.height}` : "none"],
      ["Created", `${new Date(sb.created_at).toLocaleString()} (${ago(sb.created_at)})`],
      ["Last active", ago(sb.last_active_at)],
      ["Expires", `${new Date(sb.expires_at).toLocaleString()} (${until(sb.expires_at)})`],
      ["Idle pause", `${sb.idle_timeout}s`],
    ];
    if (sb.from_snapshot) rows.push(["Forked from", sb.from_snapshot]);
    for (const [k, v] of Object.entries(sb.metadata ?? {})) rows.push([k, v]);
    dl.replaceChildren(...rows.flatMap(([k, v]) => [el("dt", {}, k), el("dd", {}, v)]));
  }

  async function refresh() {
    try {
      const r = await api(`/sandboxes/${encodeURIComponent(id)}`);
      const sb = await r.json();
      if (stopped) return;
      fill(sb);
      setStatus(`updated ${new Date().toLocaleTimeString()}`);
      if (sb.display && !feed) {
        display = sb.display;
        stage.style.aspectRatio = `${display.width} / ${display.height}`;
        screen.style.aspectRatio = `${display.width} / ${display.height}`;
        screen.append(stage, note);
        feed = new Feed(id, img, note, { fps: DETAIL_FPS, quality: 75 });
        feed.start();
        liveBtn.disabled = false;
      } else if (!sb.display && !screen.querySelector(".stage")) {
        if (!screen.dataset.headless) {
          screen.dataset.headless = "1";
          screen.append("This sandbox has no screen.");
          toolbar.hidden = true;
        }
      }
      othersControl = sb.human_control && !(live?.controlling);
      if (othersControl) liveState.textContent = "A person is controlling this screen.";
      liveChanged(liveState.textContent, liveState.dataset.kind ?? "off");
      feed?.setRunning(sb.state === "running" && !live);
    } catch (e) {
      if (stopped) return;
      if (e.status === 404) {
        setStatus("sandbox not found (deleted or expired)", true);
        feed?.setRunning(false);
      } else {
        setStatus(`acd: ${e.message}`, true);
      }
    }
    if (!stopped) timer = setTimeout(refresh, LIST_EVERY_MS);
  }

  teardown = () => {
    stopped = true;
    clearTimeout(timer);
    clearTimeout(markerTimer);
    feed?.stop();
    timeline.stop();
    live?.close();
    window.removeEventListener("pagehide", onUnload);
  };
  refresh();
  timeline.start();
}

// ---- Timeline ---------------------------------------------------------------

const TIMELINE_MAX = 500;

// Timeline streams a sandbox's activity, newest first. A command's exit is
// folded into its row. Live screen actions call onAction, so the screen can
// show where they happened; clicking a row does the same.
class Timeline {
  constructor(id, onAction) {
    this.id = id;
    this.onAction = onAction;
    this.last = 0;
    this.rows = new Map(); // exec seq -> row element
    this.ws = null;
    this.retry = null;
    this.stopped = false;
    this.list = el("ol", { class: "events" });
    this.state = el("p", { class: "soon" }, "Connecting…");
    this.node = el("div", {}, this.state, this.list);
  }

  start() { this.connect(); }

  stop() {
    this.stopped = true;
    clearTimeout(this.retry);
    this.ws?.close();
  }

  connect() {
    if (this.stopped) return;
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${proto}//${location.host}/api/sandboxes/${encodeURIComponent(this.id)}/events/ws?after=${this.last}`);
    this.ws = ws;
    let backlog = true;
    ws.onopen = () => {
      this.state.textContent = this.list.childElementCount ? "" : "No activity yet.";
      // The backlog arrives in one burst; markers are only for live actions.
      setTimeout(() => { backlog = false; }, 300);
    };
    ws.onmessage = (m) => {
      let msg;
      try { msg = JSON.parse(m.data); } catch { return; }
      if (msg.type === "event" && msg.event) {
        this.add(msg.event, !backlog);
      } else if (msg.type === "truncated") {
        this.list.append(el("li", { class: "ev note" }, "Older events were dropped from the log."));
      } else if (msg.type === "end") {
        this.stopped = true;
        this.state.textContent = "The sandbox stopped.";
      }
    };
    ws.onclose = () => {
      if (this.stopped) return;
      this.state.textContent = "Reconnecting…";
      this.retry = setTimeout(() => this.connect(), 2000);
    };
  }

  add(e, live) {
    if (e.seq <= this.last) return;
    this.last = e.seq;
    this.state.textContent = "";
    if (e.kind === "exec_exit" && this.rows.has(e.ref)) {
      const row = this.rows.get(e.ref);
      const res = row.querySelector(".result");
      res.textContent = exitText(e);
      res.className = `result ${e.error || e.timed_out || e.signal || e.exit_code ? "bad" : "ok"}`;
      this.rows.delete(e.ref);
      return;
    }
    const [label, text] = summarize(e);
    const time = el("time", { datetime: e.time }, new Date(e.time).toLocaleTimeString());
    const body = el("span", { class: "text" }, text);
    const row = el("li", { class: `ev kind-${e.kind}` }, time, el("span", { class: "label" }, label), body);
    if (e.error && e.kind !== "exec_exit") row.append(el("span", { class: "result bad" }, e.error));
    if (e.kind === "exec") {
      row.append(el("span", { class: "result running" }, e.streaming ? "running (interactive)" : "running…"));
      this.rows.set(e.seq, row);
    }
    if (e.kind === "computer" && e.coordinate && e.action !== "zoom" && e.action !== "screenshot") {
      row.classList.add("pointable");
      row.tabIndex = 0;
      row.title = "Show where on the screen";
      row.addEventListener("click", () => this.onAction(e));
      row.addEventListener("keydown", (k) => { if (k.key === "Enter") this.onAction(e); });
    }
    this.list.prepend(row);
    while (this.list.childElementCount > TIMELINE_MAX) this.list.lastElementChild.remove();
    if (live) this.onAction(e);
  }
}

window.addEventListener("hashchange", route);
route();
