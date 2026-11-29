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
      return ["finished", exitText(e)];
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
    "No computers yet. A desktop has a screen and a browser; a headless one is a plain Linux shell.");
  const newDesktop = el("button", { type: "button", class: "btn primary" }, "New desktop");
  const newHeadless = el("button", { type: "button", class: "btn" }, "New headless");
  const createState = el("span", { class: "note-line" });
  const heading = el("div", {},
    el("h1", {}, "Computers"),
    el("p", {}, "Watch what your agents do, step in, or open a shell."));
  async function create(image) {
    newDesktop.disabled = newHeadless.disabled = true;
    createState.textContent = `Starting a ${image === "base" ? "headless" : image} computer…`;
    try {
      const r = await postJSON("/sandboxes", { image });
      const sb = await r.json();
      location.hash = `#/sb/${sb.id}`;
    } catch (e) {
      createState.textContent = `Could not start it: ${e.message}`;
    } finally {
      newDesktop.disabled = newHeadless.disabled = false;
    }
  }
  newDesktop.addEventListener("click", () => create("desktop"));
  newHeadless.addEventListener("click", () => create("base"));
  $view.append(el("div", { class: "home-head" }, heading,
    el("div", { class: "actions" }, createState, newHeadless, newDesktop)), empty, grid);

  const cards = new Map(); // id -> { node, feed, update }
  let timer = null;
  let stopped = false;

  async function refresh() {
    try {
      const r = await api("/sandboxes");
      const { sandboxes } = await r.json();
      if (stopped) return;
      setStatus(`${sandboxes.length} computer${sandboxes.length === 1 ? "" : "s"} · ${new Date().toLocaleTimeString()}`);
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
  const id = el("span", { class: "card-id" }, sb.id);
  const pill = el("span", { class: "pill" });
  const sub = el("div", { class: "card-sub" });
  const last = el("div", { class: "card-last" });
  const node = el("a", { class: "card", href: `#/sb/${sb.id}` },
    thumb, el("div", { class: "card-row" }, id, pill), sub, last);

  let feed = null;
  if (sb.display) {
    thumb.append(img, note);
    feed = new Feed(sb.id, img, note, { fps: GRID_FPS, quality: 50 });
    feed.start();
  } else {
    thumb.append(el("span", { class: "headless" }, `root@${sb.id}:~$ _`));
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

// ---- Detail: one computer as a workspace ----------------------------------

const ICONS = {
  browser: `<svg viewBox="0 0 40 40" aria-hidden="true"><rect x="2" y="2" width="36" height="36" rx="10" fill="#f3f1ea"/><circle cx="20" cy="20" r="11" fill="#d9503f"/><path d="M20 9a11 11 0 0 1 9.5 5.5H20a5.5 5.5 0 0 0-4.8 2.8L10.6 9.4A11 11 0 0 1 20 9z" fill="#e8b23a"/><path d="M9.5 14.5l4.6 8a5.5 5.5 0 0 0 5.9 3l-4.6 7.9A11 11 0 0 1 9.5 14.5z" fill="#4f9a55"/><circle cx="20" cy="20" r="5" fill="#fff"/><circle cx="20" cy="20" r="3.6" fill="#3d7bd9"/></svg>`,
  terminal: `<svg viewBox="0 0 40 40" aria-hidden="true"><rect x="2" y="2" width="36" height="36" rx="10" fill="#15170f" stroke="#575b45" stroke-width="1.5"/><path d="M11 14l6 5-6 5" fill="none" stroke="#e6e6dc" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"/><path d="M19 26h9" stroke="#e6e6dc" stroke-width="2.4" stroke-linecap="round"/></svg>`,
  files: `<svg viewBox="0 0 40 40" aria-hidden="true"><rect x="2" y="2" width="36" height="36" rx="10" fill="#3d7bd9"/><path d="M9 14a3 3 0 0 1 3-3h5l3 3h8a3 3 0 0 1 3 3v9a3 3 0 0 1-3 3H12a3 3 0 0 1-3-3z" fill="#9cc2f5"/><path d="M9 18h22v8a3 3 0 0 1-3 3H12a3 3 0 0 1-3-3z" fill="#d6e6fb"/></svg>`,
  eye: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" aria-hidden="true"><path d="M2 12s3.6-7 10-7 10 7 10 7-3.6 7-10 7S2 12 2 12z"/><circle cx="12" cy="12" r="3"/></svg>`,
  pointer: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" aria-hidden="true"><path d="M5 3l14 8-6 2-3 6z"/></svg>`,
  laptop: `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" aria-hidden="true"><rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19h20"/></svg>`,
  folder: `<svg class="ficon" viewBox="0 0 42 42" aria-hidden="true"><path d="M4 11a3 3 0 0 1 3-3h9l4 4h15a3 3 0 0 1 3 3v17a3 3 0 0 1-3 3H7a3 3 0 0 1-3-3z" fill="#d9b25b"/><path d="M4 16h34v16a3 3 0 0 1-3 3H7a3 3 0 0 1-3-3z" fill="#f0cd7a"/></svg>`,
  file: `<svg class="ficon" viewBox="0 0 42 42" aria-hidden="true"><path d="M10 4h15l8 8v24a2 2 0 0 1-2 2H10a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z" fill="#e9e7dd"/><path d="M25 4v6a2 2 0 0 0 2 2h6z" fill="#bdbab0"/><path d="M13 20h15M13 25h15M13 30h10" stroke="#a5a294" stroke-width="1.6" stroke-linecap="round"/></svg>`,
  link: `<svg class="ficon" viewBox="0 0 42 42" aria-hidden="true"><path d="M10 4h15l8 8v24a2 2 0 0 1-2 2H10a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z" fill="#d7e3d0"/><path d="M17 26l8-8m-6 0h6v6" stroke="#5e7a4f" stroke-width="2" fill="none" stroke-linecap="round"/></svg>`,
};

function svg(markup) {
  const t = document.createElement("template");
  t.innerHTML = markup; // constant markup from ICONS only
  return t.content.firstElementChild;
}

function showDetail(id) {
  $crumb.textContent = id;
  const dl = el("dl", { class: "facts" });
  const del = confirmButton("Delete computer", "Click again to delete", async () => {
    try {
      await api(`/sandboxes/${encodeURIComponent(id)}`, { method: "DELETE" });
      location.hash = "#/";
    } catch (e) {
      setStatus(`delete failed: ${e.message}`, true);
    }
  });
  const info = el("section", { class: "panel" }, el("h2", {}, "Computer"), dl, el("div", { class: "toolbar" }, del));
  const timeline = new Timeline(id, (e) => showMarker(e));
  const activity = el("section", { class: "panel timeline" }, el("h2", {}, "Activity"), timeline.node);

  // The frame: a top bar, one pane per app, and a dock to switch between them.
  const liveDot = el("span", { class: "dot" });
  const appName = el("span", {}, "Screen");
  const clock = el("span", { class: "clock" });
  const top = el("div", { class: "frame-top" }, liveDot, el("b", {}, id), el("span", { class: "sep" }), appName, clock);

  const img = el("img", { alt: `Screen of ${id}`, hidden: "" });
  const note = el("span", { class: "overlay", hidden: "" });
  const marker = el("div", { class: "marker", hidden: "" });
  const liveBox = el("div", { class: "live", hidden: "" });
  const screenPane = el("div", { class: "pane" }, img, liveBox, marker, note);
  const termPane = el("div", { class: "pane", hidden: "" });
  const filesPane = el("div", { class: "pane", hidden: "" });

  const dockButtons = {};
  const dock = el("nav", { class: "dock", "aria-label": "Apps" });
  for (const [key, label] of [["screen", "Screen"], ["terminal", "Terminal"], ["files", "Files"]]) {
    const b = el("button", { type: "button", title: label, "aria-label": label, "aria-pressed": "false" },
      svg(ICONS[key === "screen" ? "browser" : key]));
    b.addEventListener("click", () => openApp(key));
    dock.append(b);
    dockButtons[key] = b;
  }
  const frame = el("div", { class: "frame" }, top, screenPane, termPane, filesPane, dock);

  // The control pill: watching or in control.
  const modeIcon = el("span", {});
  const modeText = el("span", {});
  const mode = el("span", { class: "mode" }, modeIcon, modeText);
  const controlBtn = el("button", { type: "button", class: "control-btn", disabled: "" });
  const bar = el("div", { class: "control-bar" }, mode, el("span", { class: "grow" }), controlBtn);

  $view.replaceChildren(el("div", { class: "detail" },
    el("div", { class: "workspace" }, frame, bar),
    el("div", { class: "rail" }, info, activity)));

  let feed = null;
  let timer = null;
  let stopped = false;
  let display = null;
  let markerTimer = null;
  let live = null; // LiveView while watching live or in control
  let othersControl = false;
  let current = null;
  let term = null;
  let files = null;
  const clockTimer = setInterval(() => {
    clock.textContent = new Date().toLocaleString([], { weekday: "short", hour: "2-digit", minute: "2-digit" });
  }, 1000);

  function openApp(key) {
    if (key === "screen" && !display) key = "terminal";
    current = key;
    for (const [k, b] of Object.entries(dockButtons)) b.setAttribute("aria-pressed", String(k === key));
    screenPane.hidden = key !== "screen";
    termPane.hidden = key !== "terminal";
    filesPane.hidden = key !== "files";
    appName.textContent = { screen: "Screen", terminal: "Terminal", files: "Files" }[key];
    if (key === "terminal") {
      if (!term) term = new TerminalApp(id, termPane);
      term.focus();
    }
    if (key === "files") {
      if (!files) files = new FilesApp(id, filesPane);
      else files.refresh();
    }
    updateBar();
  }

  function updateBar() {
    const controlling = live?.controlling ?? false;
    bar.classList.toggle("controlling", controlling);
    modeIcon.replaceChildren(svg(controlling ? ICONS.laptop : ICONS.eye));
    if (current !== "screen") {
      modeText.textContent = current === "terminal" ? "Your own shell, beside the agent" : "Browsing the computer's files";
    } else if (controlling) {
      modeText.textContent = "You're in control";
    } else if (othersControl) {
      modeText.textContent = "Someone else is in control";
    } else {
      modeText.textContent = live ? "Watching live" : "Watching";
    }
    controlBtn.replaceChildren();
    if (controlling) {
      controlBtn.append(el("span", { class: "rec" }), "Return control");
    } else {
      controlBtn.append(svg(ICONS.pointer), "Take control");
    }
    controlBtn.hidden = current !== "screen" || !display;
    controlBtn.disabled = !display || (!controlling && othersControl);
    liveDot.classList.toggle("live", Boolean(live));
  }

  async function setLive(on) {
    if (on && !live) {
      const { LiveView } = await import("/live.js");
      if (stopped) return;
      live = new LiveView(id, liveBox, () => updateBar());
      live.connect();
      img.hidden = true;
      liveBox.hidden = false;
      feed?.setRunning(false);
    } else if (!on && live) {
      live.close();
      live = null;
      liveBox.replaceChildren();
      liveBox.hidden = true;
      img.hidden = false;
      feed?.setRunning(true);
    }
    updateBar();
  }

  controlBtn.addEventListener("click", async () => {
    controlBtn.disabled = true;
    try {
      if (live?.controlling) {
        await live.releaseControl();
        await setLive(false);
      } else {
        await setLive(true);
        await live.takeControl();
      }
    } catch (e) {
      setStatus(`Could not take control: ${e.message}`, true);
    }
    updateBar();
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
      ["Size", `${sb.vcpu} vCPU · ${sb.memory_mib} MiB · ${sb.disk_mib} MiB disk`],
      ["Screen", sb.display ? `${sb.display.width}×${sb.display.height}` : "none"],
      ["Started", ago(sb.created_at)],
      ["Last active", ago(sb.last_active_at)],
      ["Expires", until(sb.expires_at)],
      ["Pauses after", `${Math.round(sb.idle_timeout / 60)} min idle`],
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
      setStatus(sb.state);
      if (current === null) {
        if (sb.display) {
          display = sb.display;
          screenPane.style.aspectRatio = `${display.width} / ${display.height}`;
          feed = new Feed(id, img, note, { fps: DETAIL_FPS, quality: 75 });
          feed.start();
        } else {
          dockButtons.screen.disabled = true;
        }
        openApp(sb.display ? "screen" : "terminal");
      }
      othersControl = sb.human_control && !(live?.controlling);
      feed?.setRunning(sb.state === "running" && !live);
      updateBar();
    } catch (e) {
      if (stopped) return;
      if (e.status === 404) {
        setStatus("this computer no longer exists", true);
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
    clearInterval(clockTimer);
    feed?.stop();
    timeline.stop();
    term?.close();
    live?.close();
    window.removeEventListener("pagehide", onUnload);
  };
  refresh();
  timeline.start();
}

// ---- Terminal: an interactive shell over the exec WebSocket -----------------

// TerminalApp runs bash inside a pseudo-terminal in the guest (util-linux
// `script` allocates it), sized to the window, and streams it through the
// exec WebSocket. Closing the window ends the shell.
class TerminalApp {
  constructor(id, pane) {
    this.id = id;
    this.state = el("div", { class: "term-state" }, "Starting a shell…");
    this.host = el("div", { class: "term" });
    this.path = el("span", { class: "path" }, "bash");
    const restart = el("button", { type: "button", class: "btn" }, "New shell");
    restart.addEventListener("click", () => this.start());
    pane.append(el("div", { class: "window" },
      el("div", { class: "window-bar" }, this.path, el("span", { class: "grow" }), restart),
      el("div", { class: "window-body" }, this.host, this.state)));
    this.term = new window.Terminal({
      fontFamily: '"JetBrains Mono", ui-monospace, "SF Mono", Menlo, monospace',
      fontSize: 13, cursorBlink: true, convertEol: false, scrollback: 4000,
      theme: { background: "#121410", foreground: "#e3e5d6", cursor: "#a3b56a", selectionBackground: "#3b4226",
        green: "#a3b56a", brightGreen: "#bfd184", blue: "#8fb6e0", brightBlue: "#a9c8ec", yellow: "#e0a94a", red: "#e8746a" },
    });
    this.fit = new window.FitAddon.FitAddon();
    this.term.loadAddon(this.fit);
    this.term.open(this.host);
    this.term.onData((d) => this.send({ type: "stdin", data: b64(d) }));
    this.ro = new ResizeObserver(() => this.resize());
    this.ro.observe(this.host);
    this.enc = new TextEncoder();
    this.start();
  }

  start() {
    this.ws?.close();
    this.fit.fit();
    this.term.reset();
    this.state.hidden = false;
    this.state.textContent = "Starting a shell…";
    const { cols, rows } = this.term;
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${proto}//${location.host}/api/sandboxes/${encodeURIComponent(this.id)}/exec/ws`);
    this.ws = ws;
    ws.onopen = () => {
      ws.send(JSON.stringify({
        type: "start",
        argv: ["script", "-qfec", `stty cols ${cols} rows ${rows}; cd ~ 2>/dev/null; exec bash -il`, "/dev/null"],
        env: { TERM: "xterm-256color", COLORTERM: "truecolor", LANG: "C.UTF-8" },
      }));
    };
    ws.onmessage = (m) => {
      let msg;
      try { msg = JSON.parse(m.data); } catch { return; }
      if (msg.type === "started") { this.state.hidden = true; this.term.focus(); }
      else if (msg.type === "stdout" || msg.type === "stderr") this.term.write(unb64(msg.data));
      else if (msg.type === "exit") { this.state.hidden = false; this.state.textContent = "The shell exited. Start a new one above."; }
      else if (msg.type === "error") { this.state.hidden = false; this.state.textContent = msg.error?.message ?? "error"; }
    };
    ws.onclose = () => {
      if (this.ws === ws && this.state.hidden) {
        this.state.hidden = false;
        this.state.textContent = "Disconnected. Start a new shell above.";
      }
    };
  }

  send(msg) {
    if (this.ws?.readyState === WebSocket.OPEN) this.ws.send(JSON.stringify(msg));
  }

  // Fits the terminal to its window. The shell's pty keeps the size it
  // started with; "New shell" starts one at the current size.
  resize() {
    this.fit.fit();
    this.path.textContent = `bash · ${this.term.cols}×${this.term.rows}`;
  }

  focus() { requestAnimationFrame(() => { this.fit.fit(); this.term.focus(); }); }

  close() {
    this.ro.disconnect();
    this.ws?.close();
    this.term.dispose();
  }
}

function b64(s) {
  const bytes = new TextEncoder().encode(s);
  let bin = "";
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin);
}

function unb64(s) {
  const bin = atob(s ?? "");
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

// ---- Files ------------------------------------------------------------------

const TEXT_PREVIEW_MAX = 256 * 1024;

class FilesApp {
  constructor(id, pane) {
    this.id = id;
    this.dir = "/root";
    this.path = el("span", { class: "path" });
    this.up = el("button", { type: "button", class: "btn" }, "Up");
    this.up.addEventListener("click", () => this.go(parent(this.dir)));
    this.listing = el("div", { class: "listing" });
    this.status = el("div", { class: "fstatus" });
    this.body = el("div", { class: "window-body" });
    const places = el("div", { class: "places" }, el("h3", {}, "Places"));
    this.placeButtons = [];
    for (const [label, dir] of [["root", "/root"], ["agent", "/home/agent"], ["tmp", "/tmp"], ["File system", "/"]]) {
      const b = el("button", { type: "button", class: "place" }, label);
      b.addEventListener("click", () => this.go(dir));
      b.dataset.dir = dir;
      places.append(b);
      this.placeButtons.push(b);
    }
    this.body.append(el("div", { class: "files" }, places, this.listing, this.status));
    pane.append(el("div", { class: "window" },
      el("div", { class: "window-bar" }, this.up, this.path), this.body));
    this.go(this.dir);
  }

  refresh() { this.go(this.dir); }

  async go(dir) {
    this.dir = dir;
    this.path.textContent = dir;
    this.up.disabled = dir === "/";
    for (const b of this.placeButtons) b.classList.toggle("on", b.dataset.dir === dir);
    this.closePreview();
    this.status.textContent = "Loading…";
    try {
      const r = await api(`/sandboxes/${encodeURIComponent(this.id)}/ls?path=${encodeURIComponent(dir)}`);
      const { entries } = await r.json();
      entries.sort((a, b) => (a.type === "dir") === (b.type === "dir") ? a.name.localeCompare(b.name) : a.type === "dir" ? -1 : 1);
      this.listing.replaceChildren(...entries.map((e) => this.item(e)));
      const dirs = entries.filter((e) => e.type === "dir").length;
      const size = entries.filter((e) => e.type === "file").reduce((n, e) => n + e.size, 0);
      this.status.textContent = `${dirs} folder${dirs === 1 ? "" : "s"} · ${entries.length - dirs} file${entries.length - dirs === 1 ? "" : "s"}: ${fmtBytes(size)}`;
    } catch (e) {
      this.listing.replaceChildren();
      this.status.textContent = e.status === 404 ? `${dir} does not exist` : `Could not list ${dir}: ${e.message}`;
    }
  }

  item(e) {
    const icon = e.type === "dir" ? ICONS.folder : e.type === "symlink" ? ICONS.link : ICONS.file;
    const b = el("button", { type: "button", class: "fitem", title: `${e.name} · ${e.mode} · ${fmtBytes(e.size)}` },
      svg(icon), el("span", { class: "name" }, e.name));
    b.addEventListener("dblclick", () => (e.type === "dir" ? this.go(e.path) : this.open(e)));
    b.addEventListener("keydown", (k) => { if (k.key === "Enter") (e.type === "dir" ? this.go(e.path) : this.open(e)); });
    b.addEventListener("click", () => {
      for (const n of this.listing.children) n.classList.remove("on");
      b.classList.add("on");
      this.status.textContent = `${e.path} · ${e.mode} · ${fmtBytes(e.size)} · ${new Date(e.mtime).toLocaleString()}`;
    });
    return b;
  }

  async open(e) {
    this.closePreview();
    const close = el("button", { type: "button", class: "btn" }, "Close");
    close.addEventListener("click", () => this.closePreview());
    const view = el("div", { class: "preview" },
      el("div", { class: "window-bar" }, el("span", { class: "path" }, e.path), el("span", { class: "grow" }), close));
    this.preview = view;
    this.body.append(view);
    if (e.size > TEXT_PREVIEW_MAX && !/\.(png|jpe?g|gif|webp)$/i.test(e.name)) {
      view.append(el("pre", {}, `${fmtBytes(e.size)}: too large to preview here.`));
      return;
    }
    try {
      const r = await api(`/sandboxes/${encodeURIComponent(this.id)}/files?path=${encodeURIComponent(e.path)}`);
      const blob = await r.blob();
      if (/\.(png|jpe?g|gif|webp)$/i.test(e.name)) {
        this.url = URL.createObjectURL(blob);
        view.append(el("img", { src: this.url, alt: e.name }));
      } else {
        const bytes = new Uint8Array(await blob.arrayBuffer());
        const binary = bytes.subarray(0, 4096).some((b) => b === 0);
        view.append(el("pre", {}, binary ? `Binary file, ${fmtBytes(e.size)}.` : new TextDecoder().decode(bytes)));
      }
    } catch (err) {
      view.append(el("pre", {}, `Could not open it: ${err.message}`));
    }
  }

  closePreview() {
    this.preview?.remove();
    this.preview = null;
    if (this.url) URL.revokeObjectURL(this.url);
    this.url = null;
  }
}

function parent(dir) {
  const p = dir.replace(/\/+$/, "").split("/").slice(0, -1).join("/");
  return p || "/";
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
