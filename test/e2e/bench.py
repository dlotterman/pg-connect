"""Optional measurements inside the disposable PostgreSQL 18 test container."""

import hashlib
import math
import os
from pathlib import Path
import re
import statistics
import subprocess
import tempfile
import time

DIRECT, PEER_A, PEER_B = 5432, 6432, 6433
LOCAL = ["psql", "-XqAt", "-v", "ON_ERROR_STOP=1", "-U", "postgres"]


def client(port, name="pgc-bench"):
    return LOCAL + [f"host=db.test hostaddr=127.0.0.1 port={port} dbname=postgres "
                    f"application_name={name} sslmode=verify-full channel_binding=require "
                    "sslrootcert=/var/lib/postgresql/certs/ca.crt connect_timeout=5"]


def timed(port, commands, count):
    result = subprocess.run(client(port), input="\\timing on\n" + commands,
                            text=True, stdout=subprocess.PIPE, timeout=60, check=True)
    samples = [float(v) for v in re.findall(r"^Time: ([0-9.]+) ms", result.stdout, re.M)]
    if len(samples) != count:
        raise RuntimeError(f"expected {count} statement timings, got {len(samples)}")
    return samples


def queries(port, path):
    samples = timed(port, "SELECT 1;\n" * 101, 101)[1:]  # warm the connection
    p99 = sorted(samples)[math.ceil(len(samples) * .99) - 1]
    print(f"{path} SELECT 1 median_ms={statistics.median(samples):.3f} p99_ms={p99:.3f}")


def logins(port, path):
    # Include launching psql and the first query. Use the same client on both paths.
    samples = []
    for _ in range(20):
        start = time.monotonic()
        subprocess.run(client(port) + ["-c", "SELECT 1"], check=True,
                       stdout=subprocess.DEVNULL, timeout=10)
        samples.append((time.monotonic() - start) * 1000)
    print(f"{path} new psql + TLS + SELECT 1 median_ms={statistics.median(samples):.3f}")


def copy_round_trip(port, path, directory):
    source, dest = directory / "in", directory / "out"
    source.write_bytes(b"".join(f"{i:07d}\t".encode() + b"x" * 119 + b"\n" for i in range(65536)))
    commands = (f"CREATE TEMP TABLE stream (id int, data text);\n"
                f"\\copy stream FROM '{source}'\n"
                f"\\copy (SELECT lpad(id::text,7,'0'), data FROM stream ORDER BY id) TO '{dest}'\n")
    _, incoming, outgoing = timed(port, commands, 3)
    if hashlib.sha256(source.read_bytes()).digest() != hashlib.sha256(dest.read_bytes()).digest():
        raise RuntimeError("COPY round trip changed the payload")
    mib = source.stat().st_size / 2**20
    print(f"{path} COPY FROM={mib*1000/incoming:.2f} MiB/s COPY TO={mib*1000/outgoing:.2f} MiB/s")


def wait_until(query, timeout):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        if subprocess.check_output(LOCAL + ["-c", query], text=True, timeout=5).strip() == "t":
            return
        time.sleep(.1)
    raise TimeoutError(query)


def stalled_reader():
    # Leave stdout unread so the first peer stops draining its TCP receive window.
    query = "COPY (SELECT repeat('x', 1024) FROM generate_series(1, 131072)) TO STDOUT"
    blocked = ("SELECT EXISTS (SELECT FROM pg_stat_activity WHERE application_name = "
               "'pgc-stalled' AND wait_event = 'ClientWrite')")
    with subprocess.Popen(client(PEER_A, "pgc-stalled") + ["-c", query],
                          stdout=subprocess.PIPE) as reader:
        try:
            wait_until(blocked, 15)
            wait_until("SELECT sessions_open > 0 AND NOT stale FROM pg_connect_stats()", 5)
            queries(PEER_B, "peer B during stalled COPY")
            wait_until(blocked, 5)
        finally:
            reader.terminate()
            reader.wait(timeout=5)
    start = time.monotonic()
    wait_until("SELECT sessions_open = 0 AND NOT stale FROM pg_connect_stats()", 30)
    print(f"stats reported zero sessions after {time.monotonic()-start:.2f} s")


if __name__ == "__main__":
    os.environ["LC_ALL"] = "C"
    with tempfile.TemporaryDirectory() as tmp:
        for port, path in [(DIRECT, "loopback"), (PEER_A, "tunnel")]:
            queries(port, path)
            logins(port, path)
            copy_round_trip(port, path, Path(tmp))
        stalled_reader()
        # VmHWM covers the helper's whole lifetime, including fixture startup.
        # The helper's command name, wherever it is installed.
        pid = subprocess.check_output(["pgrep", "-x", "-o", "pg-connect-help"], text=True).strip()
        status = Path(f"/proc/{int(pid)}/status").read_text()
        peak = next(line for line in status.splitlines() if line.startswith("VmHWM:"))
        print("helper peak RSS", peak.split(":", 1)[1].strip())
