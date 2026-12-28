#!/usr/bin/env python3
"""Turn a soak run's CSV files into report.html and summary.json, and check them.

    python3 -I test/soak/report.py test/soak/work/<run>

Exits 1 if a check fails. The checks are in CHECKS below; README.md says what each
one means. The report is one self-contained HTML file with no network access.
"""
import csv
import json
import statistics
import sys
from pathlib import Path

MIB = 1 << 20


def num(v):
    try:
        return float(v)
    except (TypeError, ValueError):
        return None


def read(path):
    if not path.exists():
        return []
    with open(path, newline="") as f:
        return list(csv.DictReader(f))


def main(w):
    w = Path(w)
    plan = json.loads((w / "soak.json").read_text())
    samples = read(w / "samples.csv")
    loads = read(w / "loads.csv")
    events = read(w / "events.csv")
    if not samples:
        print("no samples", file=sys.stderr)
        return 1
    for s in samples:
        s["t"] = num(s["elapsed_s"]) or 0.0
        s["h"] = s["t"] / 3600
    for e in events:
        e["t"] = num(e["elapsed_s"]) or 0.0
    cycle_s = plan["cycle_minutes"] * 60

    # Windows around planned restarts, where gaps and failures are expected.
    planned = [e["t"] for e in events if e["kind"] in ("helper_killed", "key_rotated")]
    disrupt = [e["t"] for e in events if e["kind"] in ("end_session", "freeze_requested")]

    def near(t, marks, before=5, after=60):
        return any(m - before <= t <= m + after for m in marks)

    checks = []

    def check(name, ok, detail, skipped=False):
        checks.append({"name": name, "result": "skipped" if skipped else ("pass" if ok else "fail"), "detail": detail})

    # 1. The helper stays under its memory limit.
    ratios = [num(s["memory_bytes"]) / num(s["memory_limit_bytes"]) for s in samples
              if num(s.get("memory_bytes")) and num(s.get("memory_limit_bytes"))]
    peak = max((num(s["memory_bytes"]) or 0 for s in samples), default=0)
    check("memory_within_limit", bool(ratios) and max(ratios) <= 1.0,
          f"peak {peak / MIB:.1f} MiB; highest share of the limit {max(ratios, default=0):.0%}", skipped=not ratios)

    # 2. What the helper reports about itself agrees with the kernel.
    mem_err = [abs(num(s["memory_bytes"]) - num(s["proc_rss_bytes"])) / num(s["proc_rss_bytes"])
               for s in samples if num(s.get("memory_bytes")) and num(s.get("proc_rss_bytes"))]
    fd_err = [abs(num(s["open_files"]) - num(s["proc_fds"])) for s in samples
              if num(s.get("open_files")) is not None and num(s.get("proc_fds")) is not None]
    check("self_report_matches_kernel",
          bool(mem_err) and statistics.median(mem_err) < 0.05 and (not fd_err or statistics.median(fd_err) <= 2),
          f"median memory difference {statistics.median(mem_err) if mem_err else 0:.1%}, "
          f"median descriptor difference {statistics.median(fd_err) if fd_err else 0:.0f}", skipped=not mem_err)

    # 3. Nothing grows: the helper at rest late in the run looks like it did early on.
    idle = {}
    for s in samples:
        if s["phase"] == "idle" and s.get("generation"):
            idle.setdefault(int(s["cycle"]), []).append(s)
    cycles = sorted(c for c in idle if c > 0)
    growth = {}
    if len(cycles) >= 4:
        q = max(1, len(cycles) // 4)
        first, last = cycles[:q], cycles[-q:]

        def rest(field, cs):
            return statistics.mean(statistics.median(num(s[field]) or 0 for s in idle[c]) for c in cs)

        limits = {"memory_bytes": lambda a: a * 1.10 + 8 * MIB, "goroutines": lambda a: a + 10,
                  "open_files": lambda a: a + 4, "threads": lambda a: a + 4}
        ok = True
        for field, allow in limits.items():
            a, b = rest(field, first), rest(field, last)
            growth[field] = {"first": a, "last": b}
            ok &= b <= allow(a)
        check("no_growth_at_rest", ok, "; ".join(
            f"{k}: {v['first'] / (MIB if k == 'memory_bytes' else 1):.1f} -> {v['last'] / (MIB if k == 'memory_bytes' else 1):.1f}"
            + (" MiB" if k == "memory_bytes" else "") for k, v in growth.items()))
    else:
        check("no_growth_at_rest", True, "needs at least 4 cycles after the first", skipped=True)

    # 4. Each idle phase drains to zero sessions.
    undrained = [c for c in sorted(idle) if min(num(s["sessions_open"]) or 0 for s in idle[c]) > 0]
    check("idle_drains_sessions", not undrained,
          f"{len(idle) - len(undrained)} of {len(idle)} idle phases reached 0 sessions" +
          (f"; not cycles {undrained}" if undrained else ""), skipped=not idle)

    # 5. The helper restarts only when the soak restarts it.
    gens = [int(s["generation"]) for s in samples if s.get("generation")]
    changes = sum(1 for a, b in zip(gens, gens[1:]) if b != a)
    check("planned_restarts_only", changes == len(planned),
          f"{changes} new helpers; {len(planned)} planned (kills and the key rotation)")

    # 6. Statistics stay fresh outside planned restarts.
    stale = [s for s in samples if s.get("stale") == "t" and not near(s["t"], planned)]
    check("stats_fresh", len(stale) <= max(1, len(samples) // 100),
          f"{len(stale)} stale samples of {len(samples)} outside planned restarts")

    # 7. The steady load succeeds, even in the disruption phase, except while the provider
    # is down or the helper restarts.
    main = [r for r in loads if r["lane"] == "main"]
    for r in main:
        r["t"] = num(r["elapsed_s"]) or 0.0
    # Skip any chunk that ran while the provider was frozen (20 s) or its session was
    # ending, plus 15 s to recover. A chunk's phase is the one it ended in, so use times.
    outages = [(e["t"], e["t"] + (35 if e["kind"] == "freeze_requested" else 15))
               for e in events if e["kind"] in ("end_session", "freeze_requested")]

    def overlaps_outage(r):
        start = r["t"] - (num(r.get("seconds")) or 0)
        return any(start < b and r["t"] > a for a, b in outages)

    judged = [r for r in main if not overlaps_outage(r)
              and not near(r["t"], planned, before=0, after=90)]
    bad = [r for r in judged if r["exit"] != "0" or (num(r["failed"]) or 0) > 0]
    check("steady_load_succeeds", not bad,
          f"{len(judged) - len(bad)} of {len(judged)} load chunks succeeded "
          f"({len(main) - len(judged)} not judged: they overlapped a disruption or a planned restart)" +
          (f"; failures at hours {sorted({round(r['t'] / 3600, 2) for r in bad})[:10]}" if bad else ""),
          skipped=not main)

    # 8. The tunnel comes back after each disruption.
    longest, start = 0.0, None
    for s in samples:
        down = s.get("state") not in ("up", "") and not near(s["t"], planned)
        if down and start is None:
            start = s["t"]
        elif not down and start is not None:
            longest, start = max(longest, s["t"] - start), None
    check("recovers_from_disruption", longest <= 90, f"longest time not up: {longest:.0f} s")

    # 9. The sandbox was on for the whole run.
    sandboxes = {s.get("sandbox", "") for s in samples if s.get("generation")}
    check("sandbox_on", all("seccomp" in x for x in sandboxes),
          "; ".join(sorted(x or "(none)" for x in sandboxes)))

    # 10. Every bulk copy finishes. A copy that stalls shows only as an action error.
    rounds = [e for e in events if e["kind"] == "bulk_round"]
    stalled = [e for e in events if e["kind"] == "action_error" and e["detail"].startswith("bulk")]
    stalled += [e for e in rounds if "in_exit=0" not in e["detail"]]
    check("bulk_completes", not stalled,
          f"{len(rounds)} rounds of a 66 MB download and a 33 MB upload; {len(stalled)} did not finish" +
          (f", at hours {sorted(round(e['t'] / 3600, 2) for e in stalled)[:10]}" if stalled else ""),
          skipped=not rounds)

    # ---- series for the charts --------------------------------------------------------------
    bucket = max(5.0, plan["hours"] * 3600 / 2400)

    def series(field, scale=1.0, agg=max, rows=samples):
        out, cur, key = [], [], None
        for s in rows:
            v = num(s.get(field))
            if v is None:
                continue
            k = int(s["t"] // bucket)
            if key is not None and k != key and cur:
                out.append([round(key * bucket / 3600, 4), round(agg(cur) / scale, 3)])
                cur = []
            key = k
            cur.append(v)
        if cur:
            out.append([round(key * bucket / 3600, 4), round(agg(cur) / scale, 3)])
        return out

    def rate(field, per=60.0, scale=1.0):
        """A counter as a rate, across the counter resets of a new helper."""
        out, prev = [], None
        for s in samples:
            v = num(s.get(field))
            if v is None:
                continue
            if prev is not None and s["t"] > prev[0]:
                d = v - prev[1] if v >= prev[1] else v
                out.append({"t": s["t"], "r": d / (s["t"] - prev[0]) * per / scale})
            prev = (s["t"], v)
        return series("r", agg=statistics.mean, rows=out)

    load_rows = [dict(r, t=r["t"] + (num(r["seconds"]) or 0)) for r in main if r["exit"] == "0"]
    charts = [
        {"id": "memory", "title": "Helper memory", "unit": "MiB",
         "series": [{"name": "resident", "points": series("memory_bytes", MIB)}],
         "ref": {"name": "limit", "points": series("memory_limit_bytes", MIB, agg=min)}},
        {"id": "sessions", "title": "Sessions open", "unit": "",
         "series": [{"name": "sessions", "points": series("sessions_open")}]},
        {"id": "goroutines", "title": "Goroutines", "unit": "",
         "series": [{"name": "goroutines", "points": series("goroutines")}]},
        {"id": "files", "title": "Open descriptors", "unit": "",
         "series": [{"name": "descriptors", "points": series("open_files")}]},
        {"id": "threads", "title": "OS threads", "unit": "",
         "series": [{"name": "threads", "points": series("threads")}]},
        {"id": "tps", "title": "Steady load through the tunnel", "unit": "tps",
         "series": [{"name": "tps", "points": series("tps", agg=statistics.mean, rows=load_rows)}]},
        {"id": "latency", "title": "Steady load, average latency", "unit": "ms",
         "series": [{"name": "latency", "points": series("latency_ms", agg=statistics.mean, rows=load_rows)}]},
        {"id": "refused", "title": "Refused connections", "unit": "per min",
         "series": [{"name": "no rule", "points": rate("refused_no_policy")},
                    {"name": "global limit", "points": rate("refused_global_limit")},
                    {"name": "per-peer limit", "points": rate("refused_peer_limit")}]},
        {"id": "bytes", "title": "Traffic through the tunnel", "unit": "MiB/s",
         "series": [{"name": "to PostgreSQL", "points": rate("bytes_peer_to_backend", per=1, scale=MIB)},
                    {"name": "to peers", "points": rate("bytes_backend_to_peer", per=1, scale=MIB)}]},
        {"id": "cpu", "title": "Helper CPU", "unit": "% of one core",
         "series": [{"name": "CPU", "points": rate("proc_cpu_s", per=100)}]},
        {"id": "instance", "title": "PostgreSQL instance memory (PSS)", "unit": "MiB",
         "series": [{"name": "PostgreSQL", "points": series("postgres_pss_bytes", MIB)}]},
    ]
    marks = [{"h": round(e["t"] / 3600, 4), "kind": e["kind"]} for e in events
             if e["kind"] in ("helper_killed", "key_rotated")]

    # One cycle up close: the one halfway through the run.
    mid = int(plan["hours"] * 3600 // cycle_s // 2)
    lo, hi = mid * cycle_s, (mid + 1) * cycle_s
    close_rows = [s for s in samples if lo <= s["t"] < hi]
    phases, t0 = [], lo
    for name, frac in plan["phases"]:
        phases.append({"name": name, "from": round(t0 / 3600, 4), "to": round((t0 + frac * cycle_s) / 3600, 4)})
        t0 += frac * cycle_s

    def close(field, scale=1.0, rows=close_rows):
        return [[round(s["t"] / 3600, 4), round(num(s[field]) / scale, 3)] for s in rows if num(s.get(field)) is not None]

    close_loads = [r for r in load_rows if lo <= r["t"] < hi]
    zoom = [
        {"id": "z-memory", "title": "Helper memory", "unit": "MiB",
         "series": [{"name": "resident", "points": close("memory_bytes", MIB)}],
         "ref": {"name": "limit", "points": close("memory_limit_bytes", MIB)}},
        {"id": "z-sessions", "title": "Sessions open", "unit": "", "series": [{"name": "sessions", "points": close("sessions_open")}]},
        {"id": "z-goroutines", "title": "Goroutines", "unit": "", "series": [{"name": "goroutines", "points": close("goroutines")}]},
        {"id": "z-files", "title": "Open descriptors", "unit": "", "series": [{"name": "descriptors", "points": close("open_files")}]},
        {"id": "z-tps", "title": "Steady load", "unit": "tps", "series": [{"name": "tps", "points": close("tps", rows=close_loads)}]},
    ]

    # Per-hour table.
    hours = []
    for hr in range(int(plan["hours"] + 0.999)):
        hs = [s for s in samples if hr <= s["h"] < hr + 1]
        hl = [r for r in load_rows if hr * 3600 <= r["t"] < (hr + 1) * 3600]
        if not hs:
            continue
        hours.append({
            "hour": hr,
            "tps": round(statistics.mean(num(r["tps"]) or 0 for r in hl), 1) if hl else None,
            "latency_ms": round(statistics.mean(num(r["latency_ms"]) or 0 for r in hl), 2) if hl else None,
            "memory_mib_max": round(max(num(s.get("memory_bytes")) or 0 for s in hs) / MIB, 1),
            "sessions_max": int(max(num(s.get("sessions_open")) or 0 for s in hs)),
            "goroutines_max": int(max(num(s.get("goroutines")) or 0 for s in hs)),
            "files_max": int(max(num(s.get("open_files")) or 0 for s in hs)),
        })

    failed = [c for c in checks if c["result"] == "fail"]
    summary = {"run": w.name, "plan": plan, "samples": len(samples), "load_chunks": len(loads),
               "events": len(events), "checks": checks, "growth": growth, "hours": hours,
               "result": "fail" if failed else "pass"}
    (w / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    data = {"summary": summary, "charts": charts, "zoom": zoom, "phases": phases, "marks": marks,
            "zoom_cycle": mid}
    (w / "report.html").write_text(PAGE.replace("/*DATA*/null", json.dumps(data, separators=(",", ":"))))
    for c in checks:
        print(f"{c['result'].upper():7} {c['name']}: {c['detail']}")
    print(f"report: {w / 'report.html'}")
    return 1 if failed else 0


PAGE = r"""<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>pg-connect soak report</title>
<style>
.viz-root{color-scheme:light;--surface-1:#ffffff;--page:#f9f9f9;--text-primary:#191919;--text-secondary:#666666;
 --grid:#e7e7e7;--axis:#c2c2c2;--band:#f2f2f2;--series-1:#257de0;--series-2:#f47230;--series-3:#00b894;
 --good:#006c10;--critical:#dc3c3d;--border:rgba(11,11,11,.10)}
@media (prefers-color-scheme:dark){:root:where(:not([data-theme="light"])) .viz-root{color-scheme:dark;--surface-1:#191919;
 --page:#0b0b0b;--text-primary:#efefef;--text-secondary:#9c9c9c;--grid:#303030;--axis:#474747;--band:#222222;
 --series-1:#338ced;--series-2:#e76624;--series-3:#00a888;--good:#53c556;--critical:#dc3c3d;--border:rgba(255,255,255,.10)}}
:root[data-theme="dark"] .viz-root{color-scheme:dark;--surface-1:#191919;--page:#0b0b0b;--text-primary:#efefef;
 --text-secondary:#9c9c9c;--grid:#303030;--axis:#474747;--band:#222222;--series-1:#338ced;--series-2:#e76624;
 --series-3:#00a888;--good:#53c556;--critical:#dc3c3d;--border:rgba(255,255,255,.10)}
body{margin:0}
.viz-root{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;background:var(--page);color:var(--text-primary);
 padding:24px;min-height:100vh;box-sizing:border-box}
h1{font-size:22px;margin:0 0 4px}h2{font-size:17px;margin:28px 0 8px}p.sub{color:var(--text-secondary);margin:0 0 16px}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(440px,1fr));gap:16px}
.card{background:var(--surface-1);border:1px solid var(--border);border-radius:8px;padding:12px 14px;position:relative}
.card h3{font-size:14px;margin:0 0 2px}.card .unit{color:var(--text-secondary);font-size:12px}
.legend{display:flex;gap:14px;font-size:12px;color:var(--text-secondary);margin-top:4px}
.legend i{display:inline-block;width:14px;height:2px;vertical-align:middle;margin-right:5px}
svg{display:block;width:100%;height:auto;overflow:visible}
svg text{fill:var(--text-secondary);font-size:11px;font-variant-numeric:tabular-nums}
.tip{position:absolute;pointer-events:none;background:var(--surface-1);border:1px solid var(--border);border-radius:6px;
 padding:6px 8px;font-size:12px;box-shadow:0 2px 8px rgba(0,0,0,.15);display:none;white-space:nowrap;z-index:2}
.tip b{font-size:13px}.tip .k{color:var(--text-secondary)}
table{border-collapse:collapse;background:var(--surface-1);border:1px solid var(--border);border-radius:8px;font-size:13px}
th,td{padding:6px 10px;text-align:left;border-bottom:1px solid var(--grid)}th{color:var(--text-secondary);font-weight:600}
td.n{text-align:right;font-variant-numeric:tabular-nums}
.pass{color:var(--good);font-weight:600}.fail{color:var(--critical);font-weight:600}.skipped{color:var(--text-secondary)}
</style></head>
<body><div class="viz-root">
<h1>pg-connect soak report</h1><p class="sub" id="sub"></p>
<h2>Checks</h2><table id="checks"><thead><tr><th>Result</th><th>Check</th><th>What was measured</th></tr></thead><tbody></tbody></table>
<h2>The whole run</h2><p class="sub">Each point is the highest value in its time bucket; rates are averages. Thin vertical
lines mark a killed helper or a key rotation.</p><div class="grid" id="full"></div>
<h2 id="zoomtitle">One cycle up close</h2><p class="sub">Every sample in one cycle, with its phases shaded.</p>
<div class="grid" id="zoom"></div>
<h2>Hour by hour</h2><table id="hours"><thead><tr><th>Hour</th><th>tps</th><th>Latency (ms)</th><th>Memory max (MiB)</th>
<th>Sessions max</th><th>Goroutines max</th><th>Descriptors max</th></tr></thead><tbody></tbody></table>
</div>
<script>
const D=/*DATA*/null;
const S=D.summary, css=getComputedStyle(document.querySelector('.viz-root'));
const col=i=>`var(--series-${i+1})`;
function el(tag,attrs,parent){const e=document.createElementNS('http://www.w3.org/2000/svg',tag);
 for(const k in attrs)e.setAttribute(k,attrs[k]);if(parent)parent.appendChild(e);return e;}
function h(tag,text,parent,cls){const e=document.createElement(tag);if(text!=null)e.textContent=text;if(cls)e.className=cls;
 if(parent)parent.appendChild(e);return e;}
function fmt(v){return Math.abs(v)>=100?v.toFixed(0):Math.abs(v)>=10?v.toFixed(1):v.toFixed(2);}
function hhmm(x){const m=Math.round(x*60);return `${Math.floor(m/60)}h${String(m%60).padStart(2,'0')}`;}
function nice(max){if(max<=0)return 1;const p=Math.pow(10,Math.floor(Math.log10(max)));
 for(const f of[1,2,2.5,5,10])if(f*p>=max)return f*p;return 10*p;}
function chart(host,c,opts){
 const card=h('div',null,host,'card');const t=h('h3',c.title,card);if(c.unit){h('span',' '+c.unit,t,'unit');}
 const W=440,H=170,L=44,R=56,T=10,B=22;
 const all=c.series.flatMap(s=>s.points).concat(c.ref?c.ref.points:[]);
 if(!all.length){h('p','no data',card,'skipped');return;}
 const x0=opts.x0??Math.min(...all.map(p=>p[0])),x1=opts.x1??Math.max(...all.map(p=>p[0]));
 const ymax=nice(Math.max(...all.map(p=>p[1]))*1.05);
 const X=v=>L+(v-x0)/((x1-x0)||1)*(W-L-R),Y=v=>T+(1-v/ymax)*(H-T-B);
 const svg=el('svg',{viewBox:`0 0 ${W} ${H}`,role:'img','aria-label':c.title},card);
 if(opts.phases)opts.phases.forEach((p,i)=>{if(i%2==0)el('rect',{x:X(p.from),y:T,width:X(p.to)-X(p.from),height:H-T-B,fill:'var(--band)'},svg);
  const tx=el('text',{x:(X(p.from)+X(p.to))/2,y:T+10,'text-anchor':'middle','font-size':9},svg);tx.textContent=p.name.slice(0,5);});
 for(let i=0;i<=4;i++){const v=ymax*i/4,y=Y(v);el('line',{x1:L,x2:W-R,y1:y,y2:y,stroke:i?'var(--grid)':'var(--axis)','stroke-width':1},svg);
  const tx=el('text',{x:L-6,y:y+4,'text-anchor':'end'},svg);tx.textContent=fmt(v);}
 for(let i=0;i<=4;i++){const v=x0+(x1-x0)*i/4;const tx=el('text',{x:X(v),y:H-6,'text-anchor':'middle'},svg);tx.textContent=hhmm(v);}
 (opts.marks||[]).forEach(m=>{if(m.h>=x0&&m.h<=x1)el('line',{x1:X(m.h),x2:X(m.h),y1:T,y2:H-B,stroke:'var(--axis)','stroke-width':1},svg);});
 const line=(pts,stroke,dash)=>el('polyline',{points:pts.map(p=>`${X(p[0]).toFixed(1)},${Y(p[1]).toFixed(1)}`).join(' '),
  fill:'none',stroke,'stroke-width':dash?1.5:2,'stroke-dasharray':dash?'4 3':'','stroke-linejoin':'round'},svg);
 if(c.ref&&c.ref.points.length){line(c.ref.points,'var(--text-secondary)',true);const lp=c.ref.points.at(-1);
  const tx=el('text',{x:X(lp[0])+4,y:Y(lp[1])+4},svg);tx.textContent=c.ref.name;}
 c.series.forEach((s,i)=>{if(!s.points.length)return;line(s.points,col(i));
  if(c.series.length>1){const lp=s.points.at(-1);const tx=el('text',{x:X(lp[0])+4,y:Y(lp[1])+4},svg);tx.textContent=s.name;}});
 if(c.series.length>1){const lg=h('div',null,card,'legend');c.series.forEach((s,i)=>{const sp=h('span',null,lg);
  const k=h('i',null,sp);k.style.background=col(i);sp.appendChild(document.createTextNode(s.name));});}
 // Crosshair and one tooltip for every series at the nearest x.
 const cross=el('line',{y1:T,y2:H-B,stroke:'var(--axis)','stroke-width':1,visibility:'hidden'},svg);
 const tip=h('div',null,card,'tip');
 const hit=el('rect',{x:L,y:T,width:W-L-R,height:H-T-B,fill:'transparent'},svg);
 const near=(pts,x)=>{let b=null,d=1e9;for(const p of pts){const e=Math.abs(p[0]-x);if(e<d){d=e;b=p;}}return b;};
 hit.addEventListener('pointermove',ev=>{const r=svg.getBoundingClientRect();const sx=(ev.clientX-r.left)/r.width*W;
  const xv=x0+(sx-L)/(W-L-R)*(x1-x0);cross.setAttribute('x1',sx);cross.setAttribute('x2',sx);cross.setAttribute('visibility','visible');
  tip.replaceChildren();h('div',hhmm(xv)+(opts.phases?' · '+((opts.phases.find(p=>xv>=p.from&&xv<p.to)||{}).name||''):''),tip,'k');
  const rows=c.series.map((s,i)=>[s.name,near(s.points,xv),col(i)]);if(c.ref)rows.push([c.ref.name,near(c.ref.points,xv),'var(--text-secondary)']);
  rows.forEach(([n,p,cc])=>{if(!p)return;const d=h('div',null,tip);const k=h('i',null,d);k.style.cssText=`display:inline-block;width:10px;height:2px;margin-right:5px;vertical-align:middle;background:${cc}`;
   h('b',fmt(p[1]),d);h('span',' '+n+(c.unit?' ('+c.unit+')':''),d,'k');});
  tip.style.display='block';const cr=card.getBoundingClientRect();let lx=ev.clientX-cr.left+12;if(lx>cr.width-150)lx-=170;
  tip.style.left=lx+'px';tip.style.top=(ev.clientY-cr.top-10)+'px';});
 hit.addEventListener('pointerleave',()=>{cross.setAttribute('visibility','hidden');tip.style.display='none';});
}
document.getElementById('sub').textContent=`Run ${S.run}: ${S.plan.hours} hours in ${S.plan.cycle_minutes}-minute cycles, `+
 `${S.samples} samples, ${S.load_chunks} load chunks, ${S.events} events. Result: ${S.result.toUpperCase()}.`;
const cb=document.querySelector('#checks tbody');
S.checks.forEach(c=>{const tr=h('tr',null,cb);const r=h('td',null,tr);h('span',(c.result==='pass'?'✓ ':c.result==='fail'?'✗ ':'– ')+c.result,r,c.result);
 h('td',c.name,tr);h('td',c.detail,tr);});
D.charts.forEach(c=>chart(document.getElementById('full'),c,{marks:D.marks}));
document.getElementById('zoomtitle').textContent=`One cycle up close: cycle ${D.zoom_cycle}`;
const zx0=D.phases[0].from,zx1=D.phases.at(-1).to;
D.zoom.forEach(c=>chart(document.getElementById('zoom'),c,{phases:D.phases,x0:zx0,x1:zx1,marks:D.marks}));
const hb=document.querySelector('#hours tbody');
S.hours.forEach(r=>{const tr=h('tr',null,hb);[r.hour,r.tps,r.latency_ms,r.memory_mib_max,r.sessions_max,r.goroutines_max,r.files_max]
 .forEach((v,i)=>h('td',v==null?'–':String(v),tr,i?'n':''));});
</script></body></html>
"""

if __name__ == "__main__":
    sys.exit(main(sys.argv[1]))
