// Live view: the sandbox's screen over VNC (noVNC), view-only unless this
// tab holds control. acd enforces view-only too: it drops input from viewers
// without control, so the viewOnly flag here only spares sending it.

import RFB from "./vendor/novnc/core/rfb.js";

const HEARTBEAT_MS = 10000;

async function post(id, body) {
  const r = await fetch(`/api/sandboxes/${encodeURIComponent(id)}/control`, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
    keepalive: body.action === "release",
  });
  if (!r.ok) {
    let msg = r.statusText;
    try { msg = (await r.json()).error?.message ?? msg; } catch { /* not JSON */ }
    const err = new Error(msg);
    err.status = r.status;
    throw err;
  }
  return r.status === 204 ? null : r.json();
}

export class LiveView {
  // onState(text, kind) reports connection and control changes.
  constructor(id, container, onState) {
    this.id = id;
    this.container = container;
    this.onState = onState;
    this.rfb = null;
    this.holder = null;
    this.heartbeat = null;
    this.closed = false;
  }

  get controlling() { return this.holder !== null; }

  connect() {
    this.disconnect();
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    let url = `${proto}//${location.host}/api/sandboxes/${encodeURIComponent(this.id)}/vnc/ws`;
    if (this.holder) url += `?control=${encodeURIComponent(this.holder)}`;
    const rfb = new RFB(this.container, url, { wsProtocols: ["binary"], shared: true });
    rfb.viewOnly = !this.holder;
    rfb.scaleViewport = true;
    rfb.resizeSession = false;
    rfb.showDotCursor = true;
    rfb.focusOnClick = true;
    rfb.background = "#111";
    rfb.addEventListener("connect", () => {
      this.onState(this.holder ? "Live · you are in control" : "Live · view only", this.holder ? "control" : "live");
      if (this.holder) rfb.focus();
    });
    rfb.addEventListener("disconnect", (e) => {
      if (this.rfb !== rfb || this.closed) return;
      this.rfb = null;
      this.onState(e.detail.clean ? "Live view closed" : "Live view lost (is the sandbox paused?)", "off");
    });
    this.rfb = rfb;
    this.onState("Connecting…", "connecting");
  }

  disconnect() {
    const rfb = this.rfb;
    this.rfb = null;
    rfb?.disconnect();
  }

  async takeControl() {
    const c = await post(this.id, { action: "take" });
    this.holder = c.holder;
    this.heartbeat = setInterval(() => this.beat(), HEARTBEAT_MS);
    this.connect();
  }

  async beat() {
    try {
      await post(this.id, { action: "heartbeat", holder: this.holder });
    } catch (e) {
      this.dropControl();
      this.onState(`Control lost: ${e.message}`, "off");
      this.connect();
    }
  }

  dropControl() {
    clearInterval(this.heartbeat);
    this.heartbeat = null;
    this.holder = null;
  }

  async releaseControl() {
    const holder = this.holder;
    this.dropControl();
    if (holder) {
      try { await post(this.id, { action: "release", holder }); } catch { /* expires on its own */ }
    }
    if (!this.closed) this.connect();
  }

  close() {
    this.closed = true;
    const holder = this.holder;
    this.dropControl();
    this.disconnect();
    // keepalive lets the release go out even as the page unloads.
    if (holder) post(this.id, { action: "release", holder }).catch(() => {});
  }
}
