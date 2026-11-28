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
    "No sandboxes for this key. Create one with ", el("code", {}, "acctl create -image desktop"), ".");
  $view.append(empty, grid);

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
  const node = el("a", { class: "card", href: `#/sb/${sb.id}` },
    thumb, el("div", { class: "meta" }, el("div", { class: "row" }, id, pill), sub));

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
      pill.textContent = s.state;
      pill.className = `pill state-${s.state}`;
      sub.textContent = `${s.image} · ${s.vcpu} vCPU · ${s.memory_mib} MiB · started ${ago(s.created_at)} · expires ${until(s.expires_at)}`;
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
  const info = el("section", { class: "panel" }, el("h2", {}, "Sandbox"), dl);
  const activity = el("section", { class: "panel" }, el("h2", {}, "Activity"),
    el("p", { class: "soon" }, "The activity timeline is coming next."));
  $view.replaceChildren(el("div", { class: "detail" }, screen, el("div", { class: "side" }, info, activity)));

  let feed = null;
  let timer = null;
  let stopped = false;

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
        screen.append(img, note);
        feed = new Feed(id, img, note, { fps: DETAIL_FPS, quality: 75 });
        feed.start();
      } else if (!sb.display && !screen.childElementCount) {
        screen.append("This sandbox has no screen.");
      }
      feed?.setRunning(sb.state === "running");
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
    feed?.stop();
  };
  refresh();
}

window.addEventListener("hashchange", route);
route();
