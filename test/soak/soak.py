#!/usr/bin/env python3
"""A day of light, patterned load through the tunnel, sampled every 5 seconds.

Runs inside the PostgreSQL container as root (test/soak/run.sh starts it). The load
repeats in cycles (60 minutes by default). Each cycle has the phases below, so that
every dial the helper reports moves up and comes back down many times a day. The
steady load rate follows a slow day curve: low at the start and end, highest halfway.

  steady       pgbench through peer A at the day rate
  churn        a new connection for every transaction through peer B
  idle         nothing: sessions, goroutines and memory should fall back
  bulk         COPY in and out through peer C, about 100 MiB each way per cycle
  pressure     more sessions than the limits allow, a slow reader, and an unknown peer
  reconfigure  peer B denied and allowed again, max_connections lowered and raised
  disruption   the provider ends the session, then the network freezes for 20 seconds
  cooldown     read-only load at half the day rate

Rare events: the helper is killed every quarter of the run, and the key is
rotated halfway. Output goes to $SOAK_WORK (/work): samples.csv, loads.csv,
events.csv, and soak.json with the plan. report.py turns them into a report.
"""
import csv
import json
import math
import os
import re
import signal
import socket
import subprocess
import sys
import threading
import time
from datetime import datetime, timezone
from pathlib import Path

W = Path(os.environ.get("SOAK_WORK", "/work"))
HOURS = float(os.environ.get("SOAK_HOURS", "24"))
CYCLE = float(os.environ.get("SOAK_CYCLE_MINUTES", "60")) * 60
SAMPLE = 5.0
DURATION = HOURS * 3600
LOW_TPS, HIGH_TPS = 20, 150
PEERS = {"a": 6432, "b": 6433, "c": 6434, "d": 6435}
PREFIXES = {"a": "fd20:0:ff:a::/64", "b": "fd20:0:ff:b::/64", "c": "fd20:0:ff:c::/64"}
SOURCES = {"a": "127.0.1.17", "b": "127.0.1.18", "c": "127.0.1.19"}
# Limits during the run: max_connections_per_peer is raised so that the pressure
# phase reaches the global limit too.
MAX_CONN, MAX_CONN_LOW, PER_PEER = 48, 24, 32
PRESSURE_SESSIONS = 60
PHASES = [("steady", 0.20), ("churn", 0.10), ("idle", 0.10), ("bulk", 0.10), ("pressure", 0.10),
          ("reconfigure", 0.10), ("disruption", 0.10), ("cooldown", 0.20)]
CA = "/var/lib/postgresql/certs/ca.crt"
ENV = dict(os.environ, PGPASSWORD="soak", PGCONNECT_TIMEOUT="5", LC_ALL="C")

start = time.monotonic()
stop = threading.Event()
lock = threading.Lock()


def now_iso():
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


def elapsed():
    return time.monotonic() - start


def conninfo(peer, extra=""):
    return (f"host=db.test hostaddr=127.0.0.1 port={PEERS[peer]} user=bench dbname=bench "
            f"sslmode=verify-full sslrootcert={CA} {extra}").strip()


class Log:
    """Append-only CSV files, flushed per row so a crash loses nothing."""

    def __init__(self, name, fields):
        self.f = open(W / name, "a", newline="")
        self.w = csv.DictWriter(self.f, fieldnames=fields, extrasaction="ignore")
        if self.f.tell() == 0:
            self.w.writeheader()

    def row(self, **kv):
        with lock:
            self.w.writerow(kv)
            self.f.flush()


events = Log("events.csv", ["ts", "elapsed_s", "phase", "kind", "detail"])
loads = Log("loads.csv", ["ts", "elapsed_s", "phase", "lane", "peer", "kind", "seconds", "target_tps", "clients",
                          "tps", "latency_ms", "latency_stddev_ms", "transactions", "failed", "aborted", "exit"])
SAMPLE_FIELDS = ["ts", "elapsed_s", "phase", "cycle",
                 "generation", "stale", "state", "transport", "reconnects", "sessions_open", "sessions_accepted",
                 "refused_no_policy", "refused_global_limit", "refused_peer_limit", "refused_pending_limit",
                 "backend_dial_failures", "bytes_peer_to_backend", "bytes_backend_to_peer",
                 "sessions_closed_policy_reload", "policy_generation", "tunnel_packets_dropped",
                 "memory_bytes", "memory_limit_bytes", "open_files", "open_files_limit", "goroutines", "threads",
                 "sandbox", "tunnel_backends", "backends", "proc_rss_bytes", "proc_hwm_bytes", "proc_threads",
                 "proc_fds", "proc_cpu_s", "postgres_pss_bytes", "status"]
samples = Log("samples.csv", SAMPLE_FIELDS)


def phase_at(t):
    """(cycle number, phase name, seconds into the phase, phase length) at run time t."""
    cyc, into = int(t // CYCLE), t % CYCLE
    for name, frac in PHASES:
        length = frac * CYCLE
        if into < length:
            return cyc, name, into, length
        into -= length
    return cyc, PHASES[-1][0], 0.0, 0.0


def day_rate(t):
    """The steady rate at run time t: a half cosine from LOW_TPS up to HIGH_TPS and back."""
    return LOW_TPS + (HIGH_TPS - LOW_TPS) * 0.5 * (1 - math.cos(2 * math.pi * t / DURATION))


def event(kind, detail=""):
    events.row(ts=now_iso(), elapsed_s=round(elapsed(), 1), phase=phase_at(elapsed())[1], kind=kind, detail=detail)
    print(f"{now_iso()} {kind} {detail}", flush=True)


def admin(sql, check=False, db="postgres"):
    """One statement as the superuser over the local socket."""
    r = subprocess.run(["psql", "-X", "-qAt", "-U", "postgres", "-d", db, "-v", "ON_ERROR_STOP=1", "-c", sql],
                       capture_output=True, text=True, env=ENV, timeout=60)
    if check and r.returncode != 0:
        raise RuntimeError(f"{sql}: {r.stderr.strip()}")
    return r.stdout.strip()


def harness(*args):
    """A command to the test provider's control socket, in the shared network namespace."""
    with socket.create_connection(("127.0.0.1", 7000), timeout=5) as s:
        s.sendall((" ".join(args) + "\n").encode())
        s.shutdown(socket.SHUT_WR)
        out = b""
        while chunk := s.recv(4096):
            out += chunk
    return out.decode().strip()


def host_request(action, seconds):
    """Ask run.sh on the host to do what only it can, such as freezing the provider."""
    (W / "requests").mkdir(exist_ok=True)
    name = W / "requests" / f"{int(time.time() * 1000)}-{action}-{seconds}.req"
    name.write_text(f"{action} {seconds}\n")


# ---- load ---------------------------------------------------------------------------------

PGBENCH_FIELDS = {
    "tps": re.compile(r"^tps = ([0-9.]+)", re.M),
    "latency_ms": re.compile(r"^latency average = ([0-9.]+) ms", re.M),
    "latency_stddev_ms": re.compile(r"^latency stddev = ([0-9.]+) ms", re.M),
    "transactions": re.compile(r"^number of transactions actually processed: ([0-9]+)", re.M),
    "failed": re.compile(r"^number of failed transactions: ([0-9]+)", re.M),
}


def pgbench(lane, peer, kind, seconds, rate, clients):
    """One chunk of pgbench through the tunnel. Chunks are short, so a disruption costs
    one chunk, and each chunk is one row in loads.csv."""
    args = ["pgbench", "-n", "-T", str(max(1, int(seconds))), "-c", str(clients), "-j", str(min(clients, 2)),
            "-R", f"{max(rate, 0.5):.1f}"]
    if kind == "oltp":
        args += ["-b", "tpcb-like@1", "-b", "select-only@4"]
    elif kind == "readonly":
        args += ["-b", "select-only"]
    elif kind == "churn":
        args += ["-b", "select-only", "-C"]
    args.append(conninfo(peer, f"application_name=soak-{lane}"))
    r = subprocess.run(args, capture_output=True, text=True, env=ENV, timeout=seconds + 120)
    out = r.stdout + r.stderr
    row = {k: (m.group(1) if (m := rx.search(out)) else "") for k, rx in PGBENCH_FIELDS.items()}
    row["aborted"] = len(re.findall(r"aborted", r.stderr))
    loads.row(ts=now_iso(), elapsed_s=round(elapsed(), 1), phase=phase_at(elapsed())[1], lane=lane, peer=peer,
              kind=kind, seconds=int(seconds), target_tps=round(rate, 1), clients=clients, exit=r.returncode, **row)


def lane_plan(lane, phase, rate):
    """What a load lane runs in a phase: (peer, kind, rate, clients, chunk seconds) or None."""
    if lane == "main":
        return {
            "steady": ("a", "oltp", rate, 8, 30),
            "churn": ("a", "readonly", rate / 3, 4, 30),
            "bulk": ("a", "oltp", rate / 2, 4, 30),
            "pressure": ("a", "oltp", rate / 2, 4, 30),
            "reconfigure": ("a", "oltp", rate, 8, 30),
            "disruption": ("a", "oltp", rate / 2, 4, 10),
            "cooldown": ("a", "readonly", rate / 2, 4, 30),
        }.get(phase)
    if lane == "churn":
        return {"churn": ("b", "churn", 15, 4, 20), "reconfigure": ("b", "churn", 8, 2, 10)}.get(phase)
    return None


def lane(name):
    while not stop.is_set():
        t = elapsed()
        if t >= DURATION:
            return
        _, phase, into, length = phase_at(t)
        plan = lane_plan(name, phase, day_rate(t))
        left = min(length - into, DURATION - t)
        if plan is None or left < 2:
            stop.wait(min(max(left, 0.5), 5))
            continue
        peer, kind, rate, clients, chunk = plan
        secs = min(chunk, left)
        t0 = time.monotonic()
        try:
            pgbench(name, peer, kind, secs, rate, clients)
        except subprocess.TimeoutExpired:
            event("load_timeout", f"lane={name}")
        # A chunk that fails at once, such as one through a denied peer, waits out
        # its time instead of trying again in a tight loop.
        stop.wait(max(0, secs - (time.monotonic() - t0)))


# ---- phase actions ------------------------------------------------------------------------

def psql_peer(peer, sql, timeout, extra=""):
    return subprocess.run(["psql", "-X", "-qAt", conninfo(peer, extra), "-c", sql],
                          capture_output=True, text=True, env=ENV, timeout=timeout)


BULK_FILE = Path("/tmp/soak-bulk.tsv")


def bulk(length):
    """COPY through peer C until the phase ends: 64 MiB out, 32 MiB in, a pause."""
    if not BULK_FILE.exists():
        BULK_FILE.write_text("".join(f"{i}\t{'y' * 1000}\n" for i in range(32768)))
    end = elapsed() + length - 15
    n = 0
    while elapsed() < end and not stop.is_set():
        out = subprocess.run(  # 64 MiB from the backend to the peer
            f"psql -X -qAt '{conninfo('c', 'application_name=soak-bulk')}' -c "
            "\"copy (select repeat('x', 1000) from generate_series(1, 65536)) to stdout\" | wc -c",
            shell=True, capture_output=True, text=True, env=ENV, timeout=300)
        inp = subprocess.run(  # 32 MiB from the peer to the backend
            ["psql", "-X", "-q", conninfo("c", "application_name=soak-bulk"), "-c", f"\\copy soak_bulk from '{BULK_FILE}'"],
            capture_output=True, text=True, env=ENV, timeout=300)
        n += 1
        event("bulk_round", f"n={n} out_bytes={out.stdout.strip() or 0} in_exit={inp.returncode}")
        admin("truncate soak_bulk", db="bench")
        stop.wait(10)


def pressure(length):
    """Hold more sessions than the limits allow, read one result slowly, and knock from
    a peer with no rule."""
    hold = max(5, int(length - 10))
    procs = []
    for i in range(PRESSURE_SESSIONS):
        peer = "abc"[i % 3]
        procs.append(subprocess.Popen(["psql", "-X", "-qAt", conninfo(peer, "application_name=soak-hold"),
                                       "-c", f"select pg_sleep({hold})"],
                                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=ENV))
        time.sleep(0.05)
    # The slow reader: 1.6 GB of result read at about 2 MB/s, so PostgreSQL waits on the
    # client and the helper's buffers stay full.
    slow = subprocess.Popen(
        f"psql -X -qAt '{conninfo('a', 'application_name=soak-slow')}' -c "
        "\"copy (select repeat('z', 8000) from generate_series(1, 200000)) to stdout\" | "
        "python3 -c 'import sys,time\nwhile sys.stdin.buffer.read(65536): time.sleep(0.03)'",
        shell=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=ENV)
    stop.wait(5)
    admitted = sum(1 for p in procs if p.poll() is None)
    refused = sum(1 for p in procs if p.poll() not in (None, 0))
    event("pressure_sessions", f"asked={PRESSURE_SESSIONS} admitted={admitted} refused={refused}")
    refused_unknown = 0
    end = elapsed() + hold - 5
    while elapsed() < end and not stop.is_set():
        if psql_peer("d", "select 1", 10).returncode != 0:
            refused_unknown += 1
        stop.wait(2)
    for p in procs + [slow]:
        if p.poll() is None:
            p.terminate()
    for p in procs + [slow]:
        try:
            p.wait(10)
        except subprocess.TimeoutExpired:
            p.kill()
    event("pressure_done", f"unknown_peer_refused={refused_unknown}")


def reconfigure(length):
    """Deny and allow peer B every 20 seconds while it churns, and move max_connections
    between two values every minute: the policy generation and the memory limit move."""
    end = elapsed() + length - 5
    k = 0
    while elapsed() < end and not stop.is_set():
        if k % 2 == 0:
            admin(f"select pg_connect_deny('{PREFIXES['b']}')")
            event("deny", "peer=b")
        else:
            admin(f"select pg_connect_allow('{PREFIXES['b']}', '{SOURCES['b']}')")
            event("allow", "peer=b")
        if k % 3 == 0:
            n = MAX_CONN_LOW if (k // 3) % 2 == 0 else MAX_CONN
            set_max_connections(n)
        k += 1
        stop.wait(20)
    admin(f"select pg_connect_allow('{PREFIXES['b']}', '{SOURCES['b']}')")
    set_max_connections(MAX_CONN)
    event("reconfigure_done", "peer b allowed, max_connections restored")


def set_max_connections(n):
    admin(f"alter system set pg_connect.max_connections = {n}")
    admin("select pg_reload_conf()")
    event("max_connections", str(n))


def disruption(length, cycle):
    """End the provider session, then freeze the provider for 20 seconds, as a host that
    is live-migrated or a network that drops everything would."""
    event("end_session", harness("end-session"))
    stop.wait(length * 0.3)
    if stop.is_set():
        return
    host_request("freeze", 20)
    event("freeze_requested", "20s")
    if cycle in kill_cycles:
        stop.wait(length * 0.35)
        kill_helper()
    if cycle == rotate_cycle:
        # After the freeze: a command sent to a frozen provider waits in its socket
        # and runs when it wakes, after the soak has given up on it.
        stop.wait(40)
        rotate_key()


def kill_helper():
    pid = subprocess.run(["pgrep", "-x", "-o", "pg-connect-help"], capture_output=True, text=True).stdout.strip()
    if pid:
        os.kill(int(pid), 9)
        event("helper_killed", f"pid={pid}")


def rotate_key():
    new = admin("select pg_connect_rotate_key()", check=True)
    # allow-key is idempotent: retry until the provider confirms it.
    for attempt in range(12):
        try:
            if harness("allow-key", new) == "OK":
                break
        except OSError as e:
            event("action_error", f"allow-key attempt {attempt + 1}: {e}")
        stop.wait(5)
    else:
        event("action_error", "the provider never confirmed the new key; not switching")
        return
    admin("select pg_connect_rotate_key(true)", check=True)
    event("key_rotated", "the provider accepts the new key; a new helper uses it")


cycles = max(1, int(DURATION // CYCLE))
kill_cycles = {cycles * q // 4 for q in (1, 2, 3)} - {0}
rotate_cycle = cycles // 2 + 1 if cycles >= 4 else -1


def scheduler():
    last = None
    while not stop.is_set():
        t = elapsed()
        if t >= DURATION:
            stop.set()
            return
        cyc, phase, into, length = phase_at(t)
        if (cyc, phase) != last:
            last = (cyc, phase)
            event("phase", f"cycle={cyc} {phase} rate={day_rate(t):.0f}")
            left = min(length - into, DURATION - t)
            action = {"bulk": lambda: bulk(left), "pressure": lambda: pressure(left),
                      "reconfigure": lambda: reconfigure(left), "disruption": lambda: disruption(left, cyc)}.get(phase)
            if action:
                threading.Thread(target=guard(action, phase), daemon=True).start()
        stop.wait(0.5)


def guard(fn, name):
    def run():
        try:
            fn()
        except Exception as e:  # the soak goes on; the event says what broke
            event("action_error", f"{name}: {e}")
    return run


# ---- sampling -----------------------------------------------------------------------------

STATS_SQL = """
select s.generation, s.stale, s.state, s.transport, s.reconnects, s.sessions_open, s.sessions_accepted,
       s.refused_no_policy, s.refused_global_limit, s.refused_peer_limit, s.refused_pending_limit,
       s.backend_dial_failures, s.bytes_peer_to_backend, s.bytes_backend_to_peer,
       s.sessions_closed_policy_reload, s.policy_generation, s.tunnel_packets_dropped,
       r.memory_bytes, r.memory_limit_bytes, r.open_files, r.open_files_limit, r.goroutines, r.threads,
       array_to_string(r.sandbox, ' '),
       (select count(*) from pg_stat_activity where client_addr <<= '127.0.1.0/24'),
       (select count(*) from pg_stat_activity where backend_type = 'client backend'),
       (select state from pg_connect_status())
from pg_connect_stats() s, pg_connect_resources() r
"""
SQL_FIELDS = SAMPLE_FIELDS[4:SAMPLE_FIELDS.index("tunnel_backends") + 2] + ["status"]


def postgres_pss():
    """Proportional memory of every PostgreSQL process: the instance's own footprint."""
    total = 0
    for d in Path("/proc").iterdir():
        try:
            if d.name.isdigit() and (d / "comm").read_text().strip() == "postgres":
                for line in (d / "smaps_rollup").read_text().splitlines():
                    if line.startswith("Pss:"):
                        total += int(line.split()[1]) * 1024
        except OSError:
            continue
    return total


def proc_view():
    """The kernel's view of the helper, to check what it reports about itself."""
    out = {"postgres_pss_bytes": postgres_pss()}
    pid = subprocess.run(["pgrep", "-x", "-o", "pg-connect-help"], capture_output=True, text=True).stdout.strip()
    if not pid:
        return out
    try:
        for line in Path(f"/proc/{pid}/status").read_text().splitlines():
            k, _, v = line.partition(":")
            if k in ("VmRSS", "VmHWM"):
                out["proc_" + ("rss" if k == "VmRSS" else "hwm") + "_bytes"] = int(v.split()[0]) * 1024
            elif k == "Threads":
                out["proc_threads"] = int(v)
        out["proc_fds"] = len(os.listdir(f"/proc/{pid}/fd"))
        # utime and stime, fields 14 and 15, after the command name in parentheses.
        stat = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
        out["proc_cpu_s"] = round((int(stat[11]) + int(stat[12])) / os.sysconf("SC_CLK_TCK"), 2)
    except OSError:
        pass
    return out


def sampler():
    while not stop.is_set():
        t0 = time.monotonic()
        row = {"ts": now_iso(), "elapsed_s": round(elapsed(), 1)}
        cyc, phase, _, _ = phase_at(elapsed())
        row.update(phase=phase, cycle=cyc)
        try:
            line = admin(STATS_SQL.replace("\n", " "))
            vals = line.split("|")
            if len(vals) == len(SQL_FIELDS):
                row.update(zip(SQL_FIELDS, vals))
        except subprocess.TimeoutExpired:
            row["status"] = "sample_timeout"
        row.update(proc_view())
        samples.row(**row)
        stop.wait(max(0.1, SAMPLE - (time.monotonic() - t0)))


def main():
    (W / "soak.json").write_text(json.dumps({
        "hours": HOURS, "cycle_minutes": CYCLE / 60, "sample_seconds": SAMPLE, "phases": PHASES,
        "low_tps": LOW_TPS, "high_tps": HIGH_TPS, "max_connections": MAX_CONN, "max_connections_low": MAX_CONN_LOW,
        "max_connections_per_peer": PER_PEER, "pressure_sessions": PRESSURE_SESSIONS,
        "kill_cycles": sorted(kill_cycles), "rotate_cycle": rotate_cycle,
        "started": now_iso(),
    }, indent=2) + "\n")
    admin("create table if not exists soak_bulk (id int, pad text)", check=True, db="bench")
    admin("alter table soak_bulk owner to bench", check=True, db="bench")
    event("start", f"hours={HOURS} cycle_minutes={CYCLE / 60:g} kills={sorted(kill_cycles)} rotate={rotate_cycle}")
    threads = [threading.Thread(target=f, daemon=True) for f in (sampler, scheduler)]
    threads += [threading.Thread(target=lane, args=(n,), daemon=True) for n in ("main", "churn")]
    for th in threads:
        th.start()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())
    while not stop.is_set():
        stop.wait(1)
    time.sleep(SAMPLE + 1)  # one last sample after the load stops
    event("end", "")
    (W / "done").write_text(now_iso() + "\n")


if __name__ == "__main__":
    sys.exit(main())
