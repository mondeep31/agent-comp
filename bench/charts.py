#!/usr/bin/env python3
"""Render acbench results as static SVG charts (standard library only).

    python3 bench/charts.py bench/results/<run>

Writes <run>/vs-docker.svg and <run>/parallel.svg. The SVGs follow the
reader's light or dark theme and label every value, so they read without
colour and without hover (GitHub shows them as plain images).
"""

import json
import sys
from pathlib import Path

# Categorical slots 1 and 2 of the reference palette, validated for CVD
# separation in both modes; light-mode orange is under 3:1, hence the labels.
STYLE = """
<style>
  .surface { fill: #ffffff; }
  .text { fill: #191919; font: 13px system-ui, -apple-system, 'Segoe UI', sans-serif; }
  .muted { fill: #666666; font: 12px system-ui, -apple-system, 'Segoe UI', sans-serif; }
  .title { fill: #191919; font: 600 15px system-ui, -apple-system, 'Segoe UI', sans-serif; }
  .grid { stroke: #e6e6e6; stroke-width: 1; }
  .axis { stroke: #bdbdbd; stroke-width: 1; }
  .s1 { fill: #257de0; } .s1l { stroke: #257de0; }
  .s2 { fill: #f47230; } .s2l { stroke: #f47230; }
  .tick { stroke: #191919; stroke-width: 1.5; }
  .ring { stroke: #ffffff; stroke-width: 2; }
  @media (prefers-color-scheme: dark) {
    .surface { fill: #191919; }
    .text, .title { fill: #efefef; }
    .muted { fill: #9c9c9c; }
    .grid { stroke: #303030; }
    .axis { stroke: #4a4a4a; }
    .s1 { fill: #338ced; } .s1l { stroke: #338ced; }
    .s2 { fill: #e76624; } .s2l { stroke: #e76624; }
    .tick { stroke: #efefef; }
    .ring { stroke: #191919; }
  }
</style>
"""


def esc(s):
    return str(s).replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def fmt(v):
    if v >= 100:
        return f"{v:.0f} ms"
    if v >= 10:
        return f"{v:.1f} ms"
    return f"{v:.2f} ms"


def nice_max(v):
    """Smallest of 1, 2, 2.5 or 5 times a power of ten that is at least v."""
    for mag in (1, 10, 100, 1000, 10000, 100000):
        for step in (1, 2, 2.5, 5):
            if step * mag >= v:
                return step * mag
    return v


def find(results, suite, name):
    for m in results["metrics"]:
        if m["suite"] == suite and m["name"] == name:
            return m
    return None


def svg(width, height, body, title, desc):
    return (
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" '
        f'viewBox="0 0 {width} {height}" role="img" aria-labelledby="t d">'
        f'<title id="t">{esc(title)}</title><desc id="d">{esc(desc)}</desc>'
        f'{STYLE}<rect class="surface" width="{width}" height="{height}" rx="8"/>{body}</svg>\n'
    )


def legend(x, y, items):
    out, cx = [], x
    for cls, label in items:
        out.append(f'<rect class="{cls}" x="{cx}" y="{y - 9}" width="12" height="12" rx="3"/>')
        out.append(f'<text class="text" x="{cx + 18}" y="{y + 1}">{esc(label)}</text>')
        cx += 30 + 7.5 * len(label)
    return "".join(out)


def vs_docker(results, tag):
    pairs = [
        ("New environment to first command",
         find(results, "create", "create to first command"),
         find(results, "docker", "container to first command")),
        ("Run a command (`true`) on a running one",
         find(results, "exec", "exec `true` over HTTP"),
         find(results, "docker", "docker exec `true`")),
    ]
    pairs = [p for p in pairs if p[1] and p[2]]
    if not pairs:
        return None
    width, panel_h, left, right = 760, 120, 210, 90
    height = 78 + panel_h * len(pairs) + 30
    body = [
        f'<text class="title" x="20" y="28">agent-comp microVMs vs Docker containers, same host (median, p99 tick)</text>',
        legend(20, 54, [("s1", "agent-comp (Firecracker microVM)"), ("s2", "Docker (runc container)")]),
    ]
    plot_w = width - left - right
    for i, (label, a, d) in enumerate(pairs):
        top = 78 + i * panel_h
        vmax = nice_max(max(a["p99"], d["p99"]) * 1.05)
        body.append(f'<text class="text" x="20" y="{top + 20}">{esc(label)}</text>')
        for g in range(0, 5):
            gx = left + plot_w * g / 4
            body.append(f'<line class="grid" x1="{gx:.1f}" y1="{top + 30}" x2="{gx:.1f}" y2="{top + 98}"/>')
            body.append(f'<text class="muted" x="{gx:.1f}" y="{top + 113}" text-anchor="middle">{vmax * g / 4:g}</text>')
        for j, (m, cls, name) in enumerate([(a, "s1", "agent-comp"), (d, "s2", "Docker")]):
            y = top + 36 + j * 30
            w = max(2, plot_w * m["p50"] / vmax)
            body.append(f'<text class="muted" x="{left - 10}" y="{y + 14}" text-anchor="end">{name}</text>')
            body.append(f'<rect class="{cls}" x="{left}" y="{y}" width="{w:.1f}" height="20" rx="4"/>')
            tx = left + plot_w * m["p99"] / vmax
            body.append(f'<line class="tick" x1="{tx:.1f}" y1="{y + 2}" x2="{tx:.1f}" y2="{y + 18}"/>')
            body.append(f'<text class="text" x="{max(left + w, tx) + 8:.1f}" y="{y + 15}">{fmt(m["p50"])} <tspan class="muted">p99 {fmt(m["p99"])}</tspan></text>')
        speedup = d["p50"] / a["p50"] if a["p50"] else 0
        body.append(f'<text class="muted" x="{width - 20}" y="{top + 20}" text-anchor="end">{speedup:.0f}× faster at the median</text>')
    body.append(f'<text class="muted" x="20" y="{height - 12}">milliseconds · host {esc(tag)} · Docker timed through its CLI · raw samples in results.json</text>')
    return svg(width, height, "".join(body), "agent-comp vs Docker latency",
               "; ".join(f"{l}: agent-comp {fmt(a['p50'])}, Docker {fmt(d['p50'])}" for l, a, d in pairs))


def parallel(results, tag):
    rows = []
    for m in results["metrics"]:
        if m["suite"] == "parallel" and m["name"].endswith("at once: each create"):
            k = int(m["name"].split()[0])
            batch = find(results, "parallel", f"{k} at once: whole batch to first command")
            if batch:
                rows.append((k, m["p50"], batch["p50"]))
    if len(rows) < 2:
        return None
    rows.sort()
    width, height, left, right, top, bottom = 760, 380, 70, 150, 80, 300
    kmax = rows[-1][0]
    vmax = nice_max(max(r[2] for r in rows) * 1.1)
    X = lambda k: left + (width - left - right) * (k - 1) / max(1, kmax - 1)
    Y = lambda v: bottom - (bottom - top) * v / vmax
    body = [
        '<text class="title" x="20" y="28">Creating sandboxes in parallel (median of rounds)</text>',
        legend(20, 54, [("s1", "each create (API round trip)"), ("s2", "whole batch until every sandbox ran a command")]),
    ]
    for g in range(0, 5):
        v = vmax * g / 4
        body.append(f'<line class="grid" x1="{left}" y1="{Y(v):.1f}" x2="{width - right}" y2="{Y(v):.1f}"/>')
        body.append(f'<text class="muted" x="{left - 8}" y="{Y(v) + 4:.1f}" text-anchor="end">{v:g}</text>')
    for k, _, _ in rows:
        body.append(f'<text class="muted" x="{X(k):.1f}" y="{bottom + 18}" text-anchor="middle">{k}</text>')
    body.append(f'<line class="axis" x1="{left}" y1="{bottom}" x2="{width - right}" y2="{bottom}"/>')
    body.append(f'<text class="muted" x="{(left + width - right) / 2:.0f}" y="{bottom + 38}" text-anchor="middle">sandboxes created at once</text>')
    for idx, cls, label in [(1, "s1", "each create"), (2, "s2", "whole batch")]:
        pts = " ".join(f"{X(r[0]):.1f},{Y(r[idx]):.1f}" for r in rows)
        body.append(f'<polyline class="{cls}l" fill="none" stroke-width="2" stroke-linejoin="round" points="{pts}"/>')
        for r in rows:
            body.append(f'<circle class="{cls} ring" cx="{X(r[0]):.1f}" cy="{Y(r[idx]):.1f}" r="4.5"/>')
        last = rows[-1]
        body.append(f'<text class="text" x="{X(last[0]) + 12:.1f}" y="{Y(last[idx]) + 4:.1f}">{label}: {fmt(last[idx])}</text>')
    first = rows[0]
    body.append(f'<text class="muted" x="{X(first[0]) + 8:.1f}" y="{Y(first[2]) - 10:.1f}">{fmt(first[2])}</text>')
    body.append(f'<text class="muted" x="20" y="{height - 10}">milliseconds · host {esc(tag)} · VMs capped at the run\'s memory limit · raw samples in results.json</text>')
    return svg(width, height, "".join(body), "Parallel sandbox creation",
               "; ".join(f"{k} at once: each {fmt(e)}, batch {fmt(b)}" for k, e, b in rows))


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: charts.py RESULTS_DIR")
    out = Path(sys.argv[1])
    results = json.loads((out / "results.json").read_text())
    tag = results.get("tag", "")
    for name, fn in [("vs-docker.svg", vs_docker), ("parallel.svg", parallel)]:
        s = fn(results, tag)
        if s:
            (out / name).write_text(s)
            print("wrote", out / name)


if __name__ == "__main__":
    main()
