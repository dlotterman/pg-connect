#!/usr/bin/env python3
"""Supervisor tests for pg_connect against fake_helper. Runs as root *inside* the
test container (see run_matrix.sh); every cluster runs as the postgres user.

Usage: run_tests.py --major N --out DIR [--only NAME ...] [--jobs K]
Expects: pg_connect installed into the server, /build/fake_helper compiled,
         PG binaries in /usr/lib/postgresql/N/bin.
"""
import argparse
import concurrent.futures as cf
import datetime
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import traceback
from pathlib import Path

HERE = Path(__file__).resolve().parent
FAKE = os.environ.get('FAKE_HELPER', '/build/fake_helper')
MAJOR = 0
BIN = ''
OUT = Path('/out')
EVENT = re.compile(r'^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3}) \S+ \[(\d+)\] (\w+):\s+pg_connect lifecycle event=(\w+) ?(.*)$')


class Skip(Exception):
    pass


def sh(*args, user=None, check=True, timeout=60, env=None):
    cmd = list(args)
    if user:
        cmd = ['runuser', '-u', user, '--'] + cmd
    p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout, env=env)
    if check and p.returncode != 0:
        raise AssertionError(f'{cmd} rc={p.returncode}\n{p.stdout}\n{p.stderr}')
    return p


def wait_until(fn, timeout=10, what='condition', interval=0.05):
    end = time.monotonic() + timeout
    while True:
        value = fn()
        if value:
            return value
        if time.monotonic() >= end:
            raise AssertionError(f'timeout ({timeout}s) waiting for {what}')
        time.sleep(interval)


def proc_state(pid):
    try:
        return Path(f'/proc/{pid}/stat').read_text().rsplit(')', 1)[1].split()[0]
    except (FileNotFoundError, ProcessLookupError):
        return None


def alive(pid):
    return proc_state(pid) not in (None, 'Z', 'X')


def children(pid):
    out = []
    for p in Path('/proc').glob('[0-9]*'):
        try:
            if Path(f'/proc/{p.name}/stat').read_text().rsplit(')', 1)[1].split()[1] == str(pid):
                out.append(int(p.name))
        except (OSError, IndexError):
            pass
    return out


def cmdline(pid):
    try:
        return Path(f'/proc/{pid}/cmdline').read_bytes().decode(errors='replace')
    except OSError:
        return ''


def zombies():
    out = []
    for p in Path('/proc').glob('[0-9]*'):
        try:
            data = (p / 'stat').read_text()
        except OSError:
            continue
        comm = data[data.index('(') + 1:data.rindex(')')]
        fields = data.rsplit(')', 1)[1].split()
        if fields[0] == 'Z':
            out.append((int(p.name), comm, int(fields[1])))
    return out


class Cluster:
    template = None
    _tlock = threading.Lock()

    def __init__(self, ctx, name, script='S;R;loop', enabled=True, conf='', key=True, create_ext=True, sql_mode=False):
        self.ctx, self.name = ctx, name
        self.dir = Path(tempfile.mkdtemp(prefix=f'pgc-{name}-', dir='/tmp'))
        shutil.chown(self.dir, 'postgres', 'postgres')
        self.data = self.dir / 'data'
        self.log = self.dir / 'log'
        self.helper = self.dir / 'fake_helper'
        self.control = self.dir / 'policy'
        self.keyf = self.dir / 'key'
        self.argv_out = self.dir / 'argv.out'
        self.hup_out = self.dir / 'hup.out'
        self.create_ext = create_ext
        self.worker_re = None
        shutil.copy(FAKE, self.helper)
        self.helper.chmod(0o755)
        self.keyf.write_text('seed')
        self.keyf.chmod(0o600)
        self.write_control(script)
        for p in (self.helper, self.keyf, self.control):
            shutil.chown(p, 'postgres', 'postgres')
        with Cluster._tlock:
            if Cluster.template is None:
                t = Path(tempfile.mkdtemp(prefix='pgc-template-', dir='/tmp'))
                shutil.chown(t, 'postgres', 'postgres')
                sh(f'{BIN}/initdb', '-D', str(t / 'data'), '-A', 'trust', '--no-locale', '-E', 'UTF8', user='postgres')
                Cluster.template = t / 'data'
        sh('cp', '-a', str(Cluster.template), str(self.data))
        lines = ["listen_addresses = ''", f"unix_socket_directories = '{self.dir}'",
                 "shared_preload_libraries = 'pg_connect'", "log_line_prefix = '%m [%p] '",
                 'shared_buffers = 8MB', 'max_connections = 20', 'max_wal_senders = 0', 'wal_level = minimal',
                 'fsync = off', 'max_worker_processes = 8', f"pg_connect.enabled = {'on' if enabled else 'off'}"]
        if enabled and sql_mode:
            # The setup comes from SQL; the fake helper finds its control file through ca_file.
            lines += [f"pg_connect.helper_path = '{self.helper}'", f"pg_connect.ca_file = '{self.control}'"]
        elif enabled:
            lines += [f"pg_connect.helper_path = '{self.helper}'", "pg_connect.authority = 'gw.example:443'",
                      "pg_connect.vpc = 'ns/vpc'", f"pg_connect.policy_file = '{self.control}'"]
            if key:
                lines.append(f"pg_connect.key_file = '{self.keyf}'")
        with open(self.data / 'postgresql.conf', 'a') as f:
            f.write('\n'.join(lines) + '\n' + conf + '\n')
        ctx.clusters.append(self)

    # --- control file -------------------------------------------------
    def write_control(self, script, extra=None):
        body = {'script': script, 'argv_out': str(self.argv_out), 'hup_out': str(self.hup_out),
                'golden': str(self.ctx.golden)}
        body.update(extra or {})
        self.control.write_text(''.join(f'{k}={v}\n' for k, v in body.items()))
        shutil.chown(self.control, 'postgres', 'postgres')

    def set_script(self, script, **extra):
        self.write_control(script, extra)

    # --- lifecycle ----------------------------------------------------
    def pg_ctl(self, *args, timeout=60):
        return sh(f'{BIN}/pg_ctl', '-D', str(self.data), *args, user='postgres', check=False, timeout=timeout)

    def try_start(self):
        return self.pg_ctl('-l', str(self.log), '-w', '-t', '20', 'start')

    def start_existing(self):
        p = self.try_start()
        assert p.returncode == 0, p.stdout + p.stderr + self.logtext()
        return self

    def start(self):
        p = self.try_start()
        assert p.returncode == 0, p.stdout + p.stderr + self.logtext()
        if self.create_ext:
            self.sql('CREATE EXTENSION pg_connect')
        return self

    def stop(self, mode='fast', timeout=60):
        return self.pg_ctl('-m', mode, '-w', '-t', str(timeout), 'stop', timeout=timeout + 15)

    def sql(self, q, user='postgres', check=True, db='postgres'):
        p = sh(f'{BIN}/psql', '-XAtq', '-h', str(self.dir), '-U', user, '-d', db, '-v', 'ON_ERROR_STOP=1',
               '-c', q, user='postgres', check=check, timeout=30)
        return p.stdout.strip() if check else p

    def row(self, q='SELECT * FROM pg_connect_stats()'):
        return json.loads(self.sql(f'SELECT row_to_json(s) FROM ({q}) s'))

    def ready(self):
        return self.sql('SELECT pg_connect_ready()') == 't'

    def postmaster(self):
        return int((self.data / 'postmaster.pid').read_text().split()[0])

    def destroy(self):
        self.pg_ctl('-m', 'immediate', 'stop')
        for p in Path('/proc').glob('[0-9]*'):
            try:
                if str(self.dir).encode() in (p / 'cmdline').read_bytes():
                    os.kill(int(p.name), signal.SIGKILL)
            except (OSError, ValueError):
                pass
        shutil.rmtree(self.dir, ignore_errors=True)

    # --- log ----------------------------------------------------------
    def logtext(self):
        try:
            return self.log.read_text(errors='replace')
        except FileNotFoundError:
            return ''

    def events(self, name=None):
        out = []
        for line in self.logtext().splitlines():
            m = EVENT.match(line)
            if m and (name is None or m.group(4) == name):
                kv = dict(re.findall(r'(\w+)=([^\s;:]+)', m.group(5)))
                ts = datetime.datetime.strptime(m.group(1), '%Y-%m-%d %H:%M:%S.%f').replace(tzinfo=datetime.timezone.utc).timestamp()
                out.append({'ts': ts, 'level': m.group(3), 'event': m.group(4), 'kv': kv, 'line': line})
        return out

    def worker(self):
        m = re.findall(r'pg_connect started pid=(\d+)', self.logtext())
        return int(m[-1]) if m else None

    def helper_pids(self):
        return [int(e['kv']['pid']) for e in self.events('child_forked')]

    def signal_worker(self, sig):
        os.kill(self.worker(), sig)

    def updates(self):
        """Configurations the fake helper received after its first one."""
        return self.hup_out.read_text().splitlines().count('hup') if self.hup_out.exists() else 0

    def restart_helper(self, script=None, timeout=15, **extra):
        """SIGINT the worker, optionally after rewriting the script; wait for the next fork or refusal."""
        if script is not None:
            self.set_script(script, **extra)
        n = len(self.events('child_forked')) + len(self.events('start_refused'))
        self.signal_worker(signal.SIGINT)
        wait_until(lambda: len(self.events('child_forked')) + len(self.events('start_refused')) > n,
                   timeout, 'restart (fork or refusal)')

    def assert_no_zombies(self):
        w = self.worker()
        # A helper that exits right after a backoff restart is a zombie until the worker
        # handles SIGCHLD; allow that moment. A real leak stays and still fails.
        deadline = time.time() + 2
        while True:
            z = [x for x in zombies() if x[2] == w]  # other tests' workers share the container
            if not z or time.time() > deadline:
                break
            time.sleep(0.05)
        assert not z, f'zombies: {z}'

    def wait_ready(self, timeout=10):
        wait_until(self.ready, timeout, 'pg_connect_ready() = true')


class Ctx:
    def __init__(self, name, golden):
        self.name, self.golden = name, golden
        self.clusters = []

    def cluster(self, name=None, **kw):
        c = Cluster(self, name or self.name, **kw)
        return c

    def dir_of(self, name):
        """A 0600 postgres-owned data file (grant/CA stand-ins), created on first use."""
        d = Path(tempfile.mkdtemp(prefix=f'pgc-files-{self.name}-', dir='/tmp')) if not hasattr(self, '_files') else self._files
        self._files = d
        shutil.chown(d, 'postgres', 'postgres')
        f = d / name
        if not f.exists():
            f.write_text('x')
            f.chmod(0o600)
            shutil.chown(f, 'postgres', 'postgres')
        return f

    def close(self, keep_logs):
        if hasattr(self, '_files'):
            shutil.rmtree(self._files, ignore_errors=True)
        for c in self.clusters:
            if keep_logs and c.log.exists():
                dst = OUT / 'logs'
                dst.mkdir(parents=True, exist_ok=True)
                shutil.copy(c.log, dst / f'{self.name}-{c.name}.log')
            c.destroy()


def started(c):
    return c.start()


# =============================== tests ===============================

def t_readiness(ctx):
    """R gates readiness; S alone does not; one fork/entered/ready event each."""
    c = ctx.cluster(script='S;sleep:1500;R;loop').start()
    wait_until(lambda: c.events('helper_entered'), 5, 'helper_entered')
    assert not c.ready(), 'ready after S only'
    assert c.row()['generation'] is None and c.row()['stale'] is True
    c.wait_ready()
    for ev in ('child_forked', 'helper_entered', 'listener_ready'):
        assert len(c.events(ev)) == 1, (ev, c.events(ev))
    wait_until(lambda: c.row()['generation'] is not None, 3, 'first stats packet')
    r = c.row()
    assert (r['state'], r['transport'], r['stale']) == ('up', 'h3', False), r
    g = int(c.events('child_forked')[0]['kv']['generation'])
    assert r['generation'] == g, (r['generation'], g)
    c.assert_no_zombies()


def expected_row(words):
    w = words
    h, l = w[11], w[12]
    import ipaddress
    addr = str(ipaddress.IPv6Address((h << 64) | l)) if w[10] else None
    return {'sequence': w[0], 'state': ['connecting', 'up', 'fallback', 'down', 'revoked'][w[2]],
            'transport': ['none', 'h3', 'h2'][w[3]], 'reconnects': w[4], 'tunnel_packets_in': w[5],
            'tunnel_packets_out': w[6], 'tunnel_bytes_in': w[7], 'tunnel_bytes_out': w[8],
            'tunnel_packets_dropped': w[9], 'listener_bound': bool(w[10]), 'address': addr,
            'sessions_open': w[13], 'sessions_accepted': w[14], 'refused_no_policy': w[15],
            'refused_global_limit': w[16], 'refused_peer_limit': w[17], 'refused_pending_limit': w[18],
            'backend_dial_failures': w[19], 'bytes_peer_to_backend': w[20], 'bytes_backend_to_peer': w[21],
            'sessions_closed_policy_reload': w[22], 'sessions_closed_address_change': w[23],
            'policy_generation': w[24], 'policy_rules': w[25], 'setup_latency_ms': w[26]}


def check_row(r, words):
    exp = expected_row(words)
    for k, v in exp.items():
        got = r[k]
        if k == 'address' and got is not None:
            got = got.split('/')[0]
        assert got == v, f'{k}: sql={got!r} expected={v!r}'


# Word 34's flag bits, in the order pg_connect_resources() lists them (contract section 2).
SANDBOX_BITS = [(5, 'seccomp'), (2, 'landlock-fs'), (3, 'landlock-net'), (4, 'landlock-scope'),
                (0, 'no-new-privs'), (1, 'not-dumpable')]


def resources(c):
    return c.row('SELECT * FROM pg_connect_resources()')


def expected_resources(words):
    w = words
    return {'memory_bytes': w[28], 'memory_limit_bytes': w[29], 'open_files': w[30], 'open_files_limit': w[31],
            'goroutines': w[32], 'threads': w[33], 'sandbox': [n for b, n in SANDBOX_BITS if w[34] >> b & 1],
            'landlock_abi': w[34] >> 8 & 0xff}


def check_resources(r, words, generation):
    exp = expected_resources(words)
    exp.update(generation=generation, stale=False)
    for k, v in exp.items():
        assert r[k] == v, f'{k}: sql={r[k]!r} expected={v!r}'
    assert r['observed_at'] is not None


def t_stats_decode(ctx):
    """Every column decoded from the default fake packet (words are distinct small numbers)."""
    c = ctx.cluster(script='S;R;P;hold').start()
    c.wait_ready()
    wait_until(lambda: c.row()['generation'] is not None, 3, 'packet')
    r = c.row()
    words = [r['sequence'], 0, 1, 1, 2] + [10, 11, 12, 13, 14] + [1, 0x20010db800000001, 2, 3] + list(range(14, 27)) + [0] \
        + list(range(28, 34)) + [0x053F, 0]
    check_row(r, words)
    assert r['address'] == '2001:db8:0:1::2', r['address']
    assert r['observed_at'] is not None and r['stale'] is False
    # A later packet may have arrived: only its sequence differs, and resources has none.
    check_resources(resources(c), words, r['generation'])
    assert resources(c)['sandbox'] == ['seccomp', 'landlock-fs', 'landlock-net', 'landlock-scope', 'no-new-privs', 'not-dumpable']


def golden_words(path):
    raw = bytes.fromhex(Path(path).read_text().split()[0])
    assert len(raw) == 296 and raw[:8] == b'PGCS0002', 'golden vector malformed'
    words = [int.from_bytes(raw[8 + 8 * i:16 + 8 * i], 'little') for i in range(36)]
    meta = Path(path).with_suffix('.json')
    if meta.exists():                       # cross-check the vector's own description against the hex
        doc = json.loads(meta.read_text())
        listed = [int(w['value'] if isinstance(w, dict) else w) for w in doc['words']]
        assert listed == words, f'{meta.name}: words differ from the hex'
        if 'address_words_11_12' in doc:
            import ipaddress
            assert ipaddress.IPv6Address((words[11] << 64) | words[12]) == ipaddress.IPv6Address(doc['address_words_11_12'])
        for k in ('sandbox', 'landlock_abi'):
            if k in doc.get('expect', {}):
                assert expected_resources(words)[k] == doc['expect'][k], f'{meta.name}: {k} differs from the hex'
    return words


def golden_case(ctx, path):
    words = golden_words(path)
    c = ctx.cluster(name=Path(path).parent.name + '-golden', script='S;R;golden;hold')
    c.ctx.golden = path
    c.start()
    c.wait_ready()
    wait_until(lambda: c.row()['generation'] is not None, 3, 'golden packet accepted')
    r = c.row()
    assert not c.events('status_unavailable'), c.events('status_unavailable')
    check_row(r, words)
    check_resources(resources(c), words, r['generation'])
    return words


def t_golden_vectors(ctx):
    """Decode the golden vectors through the real supervisor (word 1 patched to now by the fake helper)."""
    found = []
    for p in (HERE / 'pgcs0002-vector.hex', Path('/repo/test/contract/pgcs0002-vector.hex')):
        if p.exists():
            ctx.golden = p
            golden_case(ctx, str(p))
            found.append(str(p))
    assert found, 'no golden vector found'
    ctx.note = 'vectors: ' + ', '.join(found)


MALFORMED = [
    ('bad_length', 'S;P:len=295'), ('bad_length', 'S;P:len=297'), ('bad_length', 'S;empty'),
    ('bad_length', 'S;raw:58'), ('bad_length', 'S;raw:5052'),
    ('bad_length', 'S;P:hdr=PGCS0001,len=232'),   # the old packet from an old helper
    ('bad_header', 'S;P:hdr=PGCS0001'), ('bad_header', 'S;P:hdr=pgcs0002'), ('bad_header', 'S;P:hdr=PGIS0002'),
    ('sequence_not_increasing', 'S;P;P:w0=1'), ('sequence_not_increasing', 'S;P:w0=5;P:w0=4'),
    ('sequence_not_increasing', 'S;P:w0=0'),
    ('time_went_backwards', 'S;P;P:t=-100'), ('time_in_future', 'S;P:t=+10000'),
    ('state_out_of_range', 'S;P:w2=5'), ('transport_out_of_range', 'S;P:w3=3'),
    ('state_transport_mismatch', 'S;P:w2=1,w3=0'), ('state_transport_mismatch', 'S;P:w2=2,w3=0'),
    ('state_transport_mismatch', 'S;P:w2=0,w3=1'), ('state_transport_mismatch', 'S;P:w2=3,w3=2'),
    ('state_transport_mismatch', 'S;P:w2=4,w3=1'),
    ('bound_out_of_range', 'S;P:w10=2'),
    ('unbound_with_address', 'S;P:w10=0'), ('unbound_with_address', 'S;P:w10=0,w11=0,w12=9'),
    ('bound_without_address', 'S;P:w10=1,w11=0,w12=0'),
    ('sessions_open_above_limit', 'S;P:w13=65'),
    ('reserved_word_nonzero', 'S;P:w27=1'), ('reserved_word_nonzero', 'S;P:w35=1'),
    ('reserved_word_nonzero', 'S;P:w35=0x8000000000000000'),
    ('resource_out_of_range', 'S;P:w28=0x8000000000000000'), ('resource_out_of_range', 'S;P:w29=0xffffffffffffffff'),
    ('resource_out_of_range', 'S;P:w30=0x8000000000000000'), ('resource_out_of_range', 'S;P:w31=0x8000000000000000'),
    ('resource_out_of_range', 'S;P:w32=0x8000000000000000'), ('resource_out_of_range', 'S;P:w33=0x8000000000000000'),
    ('sandbox_out_of_range', 'S;P:w34=0x40'), ('sandbox_out_of_range', 'S;P:w34=0x80'),
    ('sandbox_out_of_range', 'S;P:w34=0x10000'), ('sandbox_out_of_range', 'S;P:w34=0x8000000000000000'),
    ('r_without_s', 'R'), ('packet_before_s', 'P;S'), ('duplicate_s', 'S;S'), ('duplicate_r', 'S;R;R'),
]


def t_malformed(ctx):
    """Each validation rule rejects, logs status_unavailable with its reason, clears readiness and closes the channel."""
    c = ctx.cluster(script='hold', conf='pg_connect.max_connections = 64').start()
    failures = []
    for reason, script in MALFORMED:
        try:
            # 'hold' keeps the helper alive after the bad packet: only the channel is closed.
            c.restart_helper(script + ';hold')
            gen = c.events('child_forked')[-1]['kv']['generation']
            wait_until(lambda: any(e['kv'].get('generation') == gen and e['kv'].get('reason') == reason
                                   for e in c.events('status_unavailable')), 5, f'reason={reason}')
            hits = [e for e in c.events('status_unavailable') if e['kv'].get('generation') == gen]
            assert len(hits) == 1 and hits[0]['kv']['reason'] == reason, [h['line'] for h in hits]
            assert not c.ready()
            r = c.row()
            assert r['generation'] is None and r['stale'] is True, r
            st = c.row('SELECT * FROM pg_connect_status()')
            assert st['state'] == 'starting' and f'rejected ({reason})' in (st['detail'] or ''), st
            assert alive(int(c.events('child_forked')[-1]['kv']['pid'])), 'channel closure must not kill the helper'
        except AssertionError as e:
            failures.append(f'{reason} / {script}: {e}')
    assert not failures, '\n'.join(failures)
    ctx.note = f'{len(MALFORMED)} malformed cases'


def t_malformed_sticky(ctx):
    """After a rejection the channel stays closed: later valid packets and R do not resurrect state."""
    c = ctx.cluster(script='S;R;P:w27=1;loop').start()
    wait_until(lambda: c.events('status_unavailable'), 5, 'rejection')
    time.sleep(2.5)
    assert not c.ready() and c.row()['generation'] is None
    assert len(c.events('status_unavailable')) == 1


def t_valid_edges(ctx):
    """Boundary values that must be accepted: no status_unavailable; last packet is visible."""
    script = ('S;R;P:t=-2000;P:w13=64;P:w2=3,w3=0;P:w2=2,w3=2;P:w2=1,w3=2;P:w2=0,w3=0,w10=0,w11=0,w12=0;'
              'P:w28=0x7fffffffffffffff,w29=0x7fffffffffffffff,w30=0x7fffffffffffffff,w31=0x7fffffffffffffff,'
              'w32=0x7fffffffffffffff,w33=0x7fffffffffffffff,w34=0xff3f;P:w28=0,w29=0,w30=0,w31=0,w32=0,w33=0,w34=0;'
              'P:w2=4,w3=0,w10=0,w11=0,w12=0,w0=18446744073709551615;hold')
    c = ctx.cluster(script=script).start()
    c.wait_ready()
    wait_until(lambda: (c.row()['sequence'] or 0) == 18446744073709551615, 5, 'last edge packet')
    r = c.row()
    assert (r['state'], r['transport'], r['listener_bound'], r['address']) == ('revoked', 'none', False, None), r
    assert not c.events('status_unavailable'), [e['line'] for e in c.events('status_unavailable')]


def t_dead_generations(ctx):
    """Queued R/stats from a child that already exited never promote readiness or publish (8 cycles, as pg-iroh)."""
    c = ctx.cluster(script='hold').start()
    scripts = ['S;R;exit:1', 'S;R;P;exit:1']
    for i in range(8):
        c.restart_helper(scripts[i % 2])
        gen = c.events('child_forked')[-1]['kv']['generation']
        wait_until(lambda: any(e['kv'].get('generation') == gen for e in c.events('helper_exit')), 5, 'exit')
        for _ in range(8):
            assert not c.ready() and c.row()['generation'] is None, f'cycle {i}: dead generation visible'
            time.sleep(0.05)
        assert not any(e['kv'].get('generation') == gen for e in c.events('listener_ready'))
    c.assert_no_zombies()
    # Then a healthy generation recovers.
    c.restart_helper('S;R;loop')
    c.wait_ready()


def t_stale(ctx):
    """One packet then silence: stats flip to stale after 3 s but keep their last values."""
    c = ctx.cluster(script='S;R;P;hold').start()
    c.wait_ready()
    wait_until(lambda: c.row()['generation'] is not None, 3, 'packet')
    assert c.row()['stale'] is False
    time.sleep(3.4)
    r = c.row()
    assert r['stale'] is True and r['state'] == 'up' and r['generation'] is not None, r
    assert not c.events('status_unavailable')


def t_stale_packet_dropped(ctx):
    """A packet older than 3 s is dropped, not a violation: the channel stays open and the next fresh packet counts."""
    c = ctx.cluster(script='S;R;P:t=-3500;sleep:300;P;hold').start()
    c.wait_ready()
    wait_until(lambda: c.events('status_resumed'), 5, 'status_resumed')
    assert len(c.events('status_dropped')) == 1 and c.events('status_resumed')[0]['kv']['dropped'] == '1'
    assert not c.events('status_unavailable')
    r = c.row()
    assert r['generation'] is not None and r['stale'] is False, r
    assert c.ready()


def t_stalled_supervisor(ctx):
    """A supervisor stopped for 4.5 s finds old packets queued; it drops them and keeps the same helper and channel."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    wait_until(lambda: c.row()['generation'] is not None, 3, 'packet')
    pids = c.helper_pids()
    c.signal_worker(signal.SIGSTOP)
    try:
        time.sleep(4.5)
    finally:
        c.signal_worker(signal.SIGCONT)
    wait_until(lambda: c.events('status_resumed'), 5, 'status_resumed')
    assert not c.events('status_unavailable'), [e['line'] for e in c.events('status_unavailable')]
    wait_until(lambda: c.row()['stale'] is False, 3, 'fresh stats')
    assert c.ready() and c.helper_pids() == pids
    ctx.note = f"dropped {c.events('status_resumed')[0]['kv']['dropped']} stale packets"


def t_binary_upgrade(ctx):
    """pg_upgrade starts servers with -b: the supervisor must not start, so no helper joins with the device key."""
    c = ctx.cluster(script='S;R;loop')
    p = c.pg_ctl('-l', str(c.log), '-o', '-b', '-w', '-t', '20', 'start')
    assert p.returncode == 0, p.stdout + p.stderr + c.logtext()
    time.sleep(2)
    assert c.events('start_skipped') and c.events('start_skipped')[0]['kv']['reason'] == 'binary_upgrade'
    assert not c.events('child_forked') and c.worker() is None
    c.stop()
    c.start()
    c.wait_ready()


def t_resources(ctx):
    """pg_connect_resources(): NULL before a sample, the largest values and every flag, stale after 3 s, an empty sandbox list."""
    big = 0x7fffffffffffffff
    edge = ','.join(f'w{i}={big}' for i in range(28, 34)) + ',w34=0xff3f'
    c = ctx.cluster(script=f'S;sleep:1500;R;P:{edge};hold').start()
    wait_until(lambda: c.events('helper_entered'), 5, 'helper_entered')
    r = resources(c)
    assert r['stale'] is True and all(v is None for k, v in r.items() if k != 'stale'), r
    c.wait_ready()
    wait_until(lambda: resources(c)['generation'] is not None, 3, 'first packet')
    r = resources(c)
    assert r['generation'] == c.row()['generation'] == int(c.events('child_forked')[-1]['kv']['generation']), r
    words = [0] * 28 + [big] * 6 + [0xff3f, 0]
    check_resources(r, words, r['generation'])
    assert r['sandbox'] == [n for _, n in SANDBOX_BITS] and r['landlock_abi'] == 255, r
    time.sleep(3.4)
    r = resources(c)
    assert r['stale'] is True and r['memory_bytes'] == big and r['landlock_abi'] == 255, r
    # Nothing on: an empty list, not NULL.
    c.restart_helper('S;R;P:w34=0;hold')
    gen = int(c.events('child_forked')[-1]['kv']['generation'])
    wait_until(lambda: resources(c)['generation'] == gen, 5, 'packet of the new generation')
    r = resources(c)
    assert r['sandbox'] == [] and r['landlock_abi'] == 0 and r['stale'] is False and r['threads'] == 33, r
    assert not c.events('status_unavailable'), [e['line'] for e in c.events('status_unavailable')]


def t_sandbox_setting(ctx):
    """pg_connect.sandbox: on sends nothing; off reaches the helper and needs a new one; back on restarts again."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    assert c.sql('SHOW pg_connect.sandbox') == 'on'
    assert not any(x.startswith('sandbox=') for x in parse_facts(wait_facts(c, 1))[-1]['settings'])
    pid = c.helper_pids()[0]
    for value, want in (('off', ['sandbox=off']), ('on', [])):
        n = len(c.helper_pids())
        c.sql(f"ALTER SYSTEM SET pg_connect.sandbox = {value}")
        c.sql('SELECT pg_reload_conf()')
        wait_until(lambda: len(c.helper_pids()) == n + 1, 10, f'new helper for sandbox = {value}')
        c.wait_ready()
        got = [x for x in parse_facts(wait_facts(c, n + 1))[-1]['settings'] if x.startswith('sandbox=')]
        assert got == want, (value, got)
    assert len(c.events('reload_restart')) == 2 and c.updates() == 0 and not alive(pid)
    c.assert_no_zombies()


def t_launch_hygiene(ctx):
    """argv and settings exactly per contract, empty GUCs omitted, fds/stdin/signals/parent-death, huge nofile limit."""
    c = ctx.cluster(script='S;R;loop')
    env_cmd = ['sh', '-c', f'ulimit -n $(ulimit -Hn); exec {BIN}/pg_ctl -D {c.data} -l {c.log} -w -t 20 start']
    t0 = time.monotonic()
    sh(*env_cmd, user='postgres')
    c.sql('CREATE EXTENSION pg_connect')
    c.wait_ready()
    nofile = int(sh('sh', '-c', 'ulimit -Hn').stdout)
    forked = c.events('child_forked')[0]['ts']
    started = datetime.datetime.strptime(next(l for l in c.logtext().splitlines() if 'pg_connect started' in l)[:23],
                                         '%Y-%m-%d %H:%M:%S.%f').replace(tzinfo=datetime.timezone.utc).timestamp()
    assert forked - started < 2.0, f'fork took {forked - started:.2f}s with nofile={nofile}'
    facts = parse_facts(c.argv_out)
    assert len(facts) == 1
    f = facts[0]
    limits = ['max-connections=64', 'max-pending=16', 'max-connections-per-peer=8', 'setup-timeout-ms=10000',
              'drain-timeout-ms=10000', 'keepalive-ms=5000']
    launch = ['pgc-supervised-v2', '--status-fd', '3', '--config-fd', '4']
    assert f['args'] == [str(c.helper)] + launch, f['args']
    # sandbox is on by default, and only off is sent.
    assert f['settings'] == ['authority=gw.example:443', 'vpc=ns/vpc', f'key-file={c.keyf}', 'backend=127.0.0.1:5432',
                             'listen-port=5432', 'http=auto', f'policy={c.control}'] + limits, f['settings']
    assert f['fds'] == [0, 1, 2, 3, 4], f['fds']
    assert f['stdin'] == '/dev/null', f['stdin']
    assert f['cloexec'] == '1', 'helper sets FD_CLOEXEC on fds 3 and 4'
    assert f['pdeathsig'] == '9', f['pdeathsig']
    assert int(f['SigBlk'], 16) == 0, f"blocked={f['SigBlk']}: no signal may stay blocked"
    assert int(f['SigIgn'], 16) == 0 and int(f['SigCgt'], 16) == 0, f
    assert f['ppid'] == str(c.worker()), (f['ppid'], c.worker())
    ctx.note = f'nofile hard limit {nofile}; fork {forked - started:.2f}s after worker start'
    # Variant: grant instead of key, endpoint, CA, non-default values.
    d = ctx.cluster(name='variant', script='S;R;loop', key=False, conf='\n'.join([
        f"pg_connect.grant_file = '{ctx.dir_of('grant')}'", "pg_connect.endpoint = 'edge.example:8443'",
        "pg_connect.server_name = 'edge.example'",
        f"pg_connect.ca_file = '{ctx.dir_of('ca')}'", "pg_connect.http = 'h2'", 'pg_connect.listen_port = 5433',
        "pg_connect.backend_address = '127.0.0.9:6543'", 'pg_connect.max_connections = 7', 'pg_connect.max_pending = 3',
        'pg_connect.max_connections_per_peer = 2', 'pg_connect.setup_timeout_ms = 2500',
        'pg_connect.drain_timeout_ms = 3s', 'pg_connect.keepalive_ms = 2000', 'pg_connect.sandbox = off']))
    d.start()
    d.wait_ready()
    got = parse_facts(d.argv_out)[0]
    assert got['args'] == [str(d.helper)] + launch, got['args']
    assert got['settings'] == ['authority=gw.example:443', 'endpoint=edge.example:8443', 'server-name=edge.example', 'vpc=ns/vpc',
                               f"ca-file={ctx.dir_of('ca')}", f"grant-file={ctx.dir_of('grant')}", 'backend=127.0.0.9:6543',
                               'listen-port=5433', 'http=h2', 'sandbox=off', f'policy={d.control}', 'max-connections=7', 'max-pending=3',
                               'max-connections-per-peer=2', 'setup-timeout-ms=2500', 'drain-timeout-ms=3000',
                               'keepalive-ms=2000'], got['settings']
    # Variant: OAuth settings; the socket defaults to $PGDATA.
    o = ctx.cluster(name='oauthargs', script='S;R;loop', conf='\n'.join([
        "pg_connect.oauth_issuer = 'https://auth.example'", "pg_connect.oauth_audience = 'db-1'",
        "pg_connect.oauth_identity_claim = 'sub'", f"pg_connect.oauth_ca_file = '{ctx.dir_of('oca')}'"]))
    o.start()
    o.wait_ready()
    got = [x for x in parse_facts(o.argv_out)[0]['settings'] if x.startswith('oauth-')]
    assert got == ['oauth-issuer=https://auth.example', 'oauth-audience=db-1', 'oauth-identity-claim=sub',
                   f"oauth-ca-file={ctx.dir_of('oca')}", f'oauth-socket={o.data}/pg_connect_oauth.sock'], got
    # Minimal OAuth (issuer + audience, explicit socket): claim and CA omitted.
    m = ctx.cluster(name='oauthmin', script='S;R;loop', conf='\n'.join([
        "pg_connect.oauth_issuer = 'https://auth.example'", "pg_connect.oauth_audience = 'db-1'",
        "pg_connect.oauth_socket = '/run/pgc.sock'"]))
    m.start()
    m.wait_ready()
    got = [x for x in parse_facts(m.argv_out)[0]['settings'] if x.startswith('oauth-')]
    assert got == ['oauth-issuer=https://auth.example', 'oauth-audience=db-1', 'oauth-socket=/run/pgc.sock'], got
    # Default socket too long for sun_path: the server refuses to start and names the setting.
    L = ctx.cluster(name='l' * 80, script='S;R;loop', conf="pg_connect.oauth_issuer = 'https://auth.example'\npg_connect.oauth_audience = 'db-1'")
    pr = L.try_start()
    txt = L.logtext() + pr.stdout + pr.stderr
    assert pr.returncode != 0 and 'pg_connect.oauth_socket' in txt and '107 bytes' in txt, txt[-400:]


def parse_facts(path):
    out, cur = [], None
    for line in Path(path).read_text().splitlines():
        if line.startswith('START'):
            cur = {'args': [], 'settings': [], 'fds': []}
            cur['ppid'] = re.search(r'ppid=(\d+)', line)[1]
        elif line.startswith('ARG '):
            cur['args'].append(line[4:])
        elif line.startswith('SET '):
            cur['settings'].append(line[4:])
        elif line.startswith('FDS_CLOEXEC'):
            cur['cloexec'] = line.split()[1]
        elif line.startswith('FD '):
            cur['fds'].append(int(line.split()[1]))
        elif line.startswith('STDIN '):
            cur['stdin'] = line.split(None, 1)[1]
        elif line.startswith('PDEATHSIG'):
            cur['pdeathsig'] = line.split()[1]
        elif line.startswith(('SigBlk', 'SigIgn', 'SigCgt')):
            k, v = line.split(':')
            cur[k] = v.strip()
        elif line == 'END':
            cur['fds'].sort()
            out.append(cur)
    return out


def t_sighup(ctx):
    """SIGHUP (kill and pg_reload_conf) sends the settings to the live helper; no restart."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    pid = c.helper_pids()[0]
    c.signal_worker(signal.SIGHUP)
    wait_until(lambda: c.updates() == 1, 5, 'first configuration update')
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: c.updates() == 2, 5, 'reload via pg_reload_conf')
    assert len(c.events('reload_forwarded')) == 2
    assert c.helper_pids() == [pid] and alive(pid) and c.ready()


def t_policy_dir_restart(ctx):
    """Moving the policy file to another directory starts a new helper: Landlock keeps the old one out of it."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    pid = c.helper_pids()[0]
    other = c.dir / 'policies'
    other.mkdir()
    moved = other / 'policy'
    moved.write_text(c.control.read_text())
    for p in (other, moved):
        shutil.chown(p, 'postgres', 'postgres')
    c.sql(f"ALTER SYSTEM SET pg_connect.policy_file = '{moved}'")
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: len(c.helper_pids()) == 2, 10, 'new helper')
    c.wait_ready()
    assert len(c.events('reload_restart')) == 1 and not alive(pid) and c.updates() == 0
    assert f'policy={moved}' in parse_facts(wait_facts(c, 2))[-1]['settings']
    # Without the sandbox, the running helper may read any directory, so the move is applied live.
    c.sql("ALTER SYSTEM SET pg_connect.sandbox = off")
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: len(c.helper_pids()) == 3, 10, 'helper without the sandbox')
    c.wait_ready()
    pid = c.helper_pids()[-1]
    c.sql(f"ALTER SYSTEM SET pg_connect.policy_file = '{c.control}'")
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: c.updates() == 1, 5, 'update')
    assert c.helper_pids()[-1] == pid and len(c.events('reload_restart')) == 2
    c.assert_no_zombies()


def t_live_settings(ctx):
    """Limits, timers and the policy path reach the running helper; other settings restart it; bad ones do neither."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    pid = c.helper_pids()[0]

    def alter(**kv):
        for k, v in kv.items():
            c.sql(f"ALTER SYSTEM SET pg_connect.{k} = '{v}'")
        c.sql('SELECT pg_reload_conf()')

    moved = c.dir / 'policy2'
    moved.write_text(c.control.read_text())
    shutil.chown(moved, 'postgres', 'postgres')
    # The fake reports 3 open sessions; a limit of 2 below that must not make its packets invalid.
    alter(max_connections=2, max_pending=3, max_connections_per_peer=1, setup_timeout_ms='2s', drain_timeout_ms='1s',
          keepalive_ms='4s', policy_file=moved)
    wait_until(lambda: c.updates() == 1, 5, 'update')
    got = c.hup_out.read_text().splitlines()
    for want in (f'policy={moved}', 'max-connections=2', 'max-pending=3', 'max-connections-per-peer=1', 'setup-timeout-ms=2000',
                 'drain-timeout-ms=1000', 'keepalive-ms=4000', 'authority=gw.example:443'):
        assert f'SET {want}' in got, (want, got)
    time.sleep(2.5)
    assert c.helper_pids() == [pid] and c.row()['stale'] is False and not c.events('status_unavailable')

    # An unusable value or combination: PostgreSQL or the worker refuses it, and the helper keeps running.
    p = c.sql("ALTER SYSTEM SET pg_connect.vpc = 'nonsense'", check=False)
    assert p.returncode != 0 and 'namespace/name' in p.stderr, p.stderr
    alter(authority='')
    ev = wait_until(lambda: c.events('reload_refused'), 5, 'refused reload')[0]
    assert ev['level'] == 'WARNING' and 'pg_connect.authority must be set' in ev['line'], ev['line']
    alter(authority='gw2.example:443', key_file='/nonexistent')
    ev = wait_until(lambda: c.events('reload_refused')[1:], 5, 'refused reload')[0]
    assert ev['kv']['reason'] == 'bad_file' and ev['kv']['file'] == 'key_file', ev['line']
    assert c.helper_pids() == [pid] and alive(pid) and c.ready() and c.updates() == 1

    # A new gateway needs a new helper; PostgreSQL keeps running.
    pm = c.postmaster()
    alter(key_file=c.keyf, max_connections=64)  # the fake's 3 sessions are too many for a new helper with a limit of 2
    wait_until(lambda: len(c.helper_pids()) == 2, 10, 'new helper')
    c.wait_ready()
    assert len(c.events('reload_restart')) == 1 and not alive(pid) and c.postmaster() == pm
    assert 'authority=gw2.example:443' in parse_facts(wait_facts(c, 2))[-1]['settings']
    c.assert_no_zombies()

    # A refused start waits for its retry; a reload with the fix starts at once.
    shutil.move(c.keyf, str(c.keyf) + '.gone')
    c.restart_helper()
    wait_until(lambda: len(c.events('start_refused')) >= 4, 15, 'backoff')
    n = len(c.helper_pids())
    shutil.move(str(c.keyf) + '.gone', c.keyf)
    t0 = time.monotonic()
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: len(c.helper_pids()) > n, 3, 'immediate start')
    ctx.note = f'start {time.monotonic() - t0:.2f}s after the reload'


def wait_facts(c, n):
    """The argv_out file once it describes n starts."""
    wait_until(lambda: c.argv_out.read_text().count('END\n') >= n, 5, 'facts')
    return c.argv_out


def t_deaf_helper(ctx):
    """A helper that stops reading its settings can't block the worker; it is replaced once the queue is full."""
    c = ctx.cluster(script='S;R;loop', conf='pg_connect.drain_timeout_ms = 1s')
    c.set_script('S;R;loop', deaf='1')
    c.start()
    c.wait_ready()
    for i in range(2000):
        c.signal_worker(signal.SIGHUP)
        if len(c.helper_pids()) > 1:
            break
        time.sleep(0.02)
    wait_until(lambda: len(c.helper_pids()) > 1, 5, 'replacement')
    assert 'could not send settings to the helper' in c.logtext()
    ctx.note = f'{len(c.events("reload_forwarded"))} updates queued first'


def t_sigint_restart(ctx):
    """SIGINT: old helper reaped, new generation, readiness cleared before the new helper is ready."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    wait_until(lambda: c.row()['generation'] is not None, 3, 'first packet')
    seen = [c.row()['generation']]
    for i in range(3):
        old = c.helper_pids()[-1]
        c.set_script('S;sleep:2000;R;loop')
        c.signal_worker(signal.SIGINT)
        wait_until(lambda: not c.ready(), 1, 'readiness cleared')
        wait_until(lambda: len(c.helper_pids()) == i + 2, 5, 'new fork')
        assert proc_state(old) is None, f'old helper {old} still present ({proc_state(old)})'
        assert not c.ready() and c.row()['generation'] is None, 'old generation visible while new helper not ready'
        c.wait_ready(8)
        wait_until(lambda: c.row()['generation'] is not None, 3, 'new packet')
        g = c.row()['generation']
        assert g > seen[-1], (g, seen)
        assert g == int(c.events('child_forked')[-1]['kv']['generation'])
        seen.append(g)
    assert len(c.events('child_forked')) == 4 and 'administrator requested helper restart' in c.logtext()
    c.assert_no_zombies()


def t_exit_codes(ctx):
    """Each exit code but 4 restarts (retry logged); code 2 logs at WARNING, others at LOG; signal deaths decoded."""
    c = ctx.cluster(script='hold').start()
    for code in (0, 1, 2, 3, 5, 6, 7):
        c.restart_helper(f'S;exit:{code}')
        gen = c.events('child_forked')[-1]['kv']['generation']
        ev = wait_until(lambda: [e for e in c.events('helper_exit') if e['kv'].get('generation') == gen], 5, f'exit {code}')[0]
        assert ev['kv']['exit_code'] == str(code), ev['line']
        assert ev['level'] == ('WARNING' if code == 2 else 'LOG'), ev['line']
        assert 'ready_cleared=true' in ev['line']
        wait_until(lambda: 'retry in 1 seconds' in c.logtext().split(ev['line'])[-1], 3, 'retry log')
        assert not c.ready()
    assert 'reason=bad_configuration' in c.logtext() and 'reason=credential_revoked' in c.logtext()
    c.restart_helper('exit:7')
    wait_until(lambda: c.events('helper_startup_unconfirmed'), 5, 'startup_unconfirmed (no S)')
    c.restart_helper('S;die:9')
    ev = wait_until(lambda: [e for e in c.events('helper_exit') if e['kv'].get('signal') == '9'], 5, 'signal exit')[0]
    assert ev['kv']['core_dumped'] == 'false'
    c.restart_helper('S;R;die:11')
    wait_until(lambda: [e for e in c.events('helper_exit') if e['kv'].get('signal') == '11'], 5, 'sigsegv exit')
    c.assert_no_zombies()


def t_replaced_parks(ctx):
    """Exit 4 (session replaced) parks: WARNING, no restart; pg_reload_conf() and SIGINT each resume."""
    c = ctx.cluster(script='S;R;exit:4').start()
    ev = wait_until(lambda: c.events('parked'), 8, 'parked')[0]
    assert ev['level'] == 'WARNING' and ev['kv']['reason'] == 'session_replaced', ev['line']
    forks = len(c.events('child_forked'))
    time.sleep(4)  # an unparked supervisor would have retried after 1 s, then 2 s
    assert len(c.events('child_forked')) == forks and not any(alive(p) for p in c.helper_pids()) and not c.ready()
    assert 'retry in' not in c.logtext().split(ev['line'])[-1]
    c.set_script('S;R;exit:4')
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: len(c.events('parked')) == 2, 8, 'unpark by reload, then parked again')
    assert len(c.events('unparked')) == 1 and len(c.events('child_forked')) == forks + 1
    c.set_script('S;R;hold')
    c.restart_helper()
    c.wait_ready(8)
    assert len(c.events('parked')) == 2
    c.assert_no_zombies()


def backoff_trace(c, retries, forks):
    wait_until(lambda: len(re.findall(r'pg_connect retry in', c.logtext())) >= retries and len(c.events('child_forked')) >= forks,
               120, 'backoff trace', interval=0.25)


def timing_gaps(c):
    """Seconds from each helper_exit log line to the next child_forked."""
    exits, forks = c.events('helper_exit'), c.events('child_forked')
    return [forks[i + 1]['ts'] - exits[i]['ts'] for i in range(min(len(exits), len(forks) - 1))]


def retries(c):
    return [int(x) for x in re.findall(r'pg_connect retry in (\d+) seconds', c.logtext())]


def t_backoff_cap(ctx):
    """1, 2, 4, 8, 16, 30, 30 s: logged delays and measured gaps; helper reaped each time."""
    c = ctx.cluster(script='S;exit:1').start()
    stop = threading.Event()
    zs = {}

    def watch():
        while not stop.is_set():
            w = c.worker()
            now = time.monotonic()
            for z in zombies():
                if z[2] == w:
                    zs.setdefault(z[0], [now, now])[1] = now
            time.sleep(0.05)
    th = threading.Thread(target=watch, daemon=True)
    th.start()
    try:
        backoff_trace(c, 7, 7)
    finally:
        stop.set()
        th.join()
    assert retries(c)[:7] == [1, 2, 4, 8, 16, 30, 30], retries(c)
    gaps = timing_gaps(c)[:6]
    for want, got in zip([1, 2, 4, 8, 16, 30], gaps):
        assert want - 0.05 <= got <= want + 0.8, (want, got, gaps)
    # A dead child may stay a zombie for at most about one poll interval (200 ms).
    assert all(b - a < 1.0 for a, b in zs.values()), zs
    ctx.note = f'gaps {[round(g, 2) for g in gaps]}'
    c.assert_no_zombies()


def t_backoff_reset(ctx):
    """A helper alive >= 60 s resets the delay to 1 s; doubling resumes from there; exit 2 -> WARNING."""
    c = ctx.cluster(script='S;R;loop', conf='')
    c.write_control('S;R;loop', {'script.1': 'S;exit:1', 'script.2': 'S;exit:1', 'script.3': 'S;R;sleep:61000;exit:3',
                                 'script.4': 'S;exit:1', 'script.5': 'S;exit:2'})
    c.start()
    wait_until(lambda: len(retries(c)) >= 5 and len(c.events('child_forked')) >= 6, 150, 'five exits', interval=0.5)
    assert retries(c)[:5] == [1, 2, 1, 2, 4], retries(c)
    gaps = timing_gaps(c)[:5]
    for want, got in zip([1, 2, 1, 2, 4], gaps):
        assert want - 0.05 <= got <= want + 0.8, (want, got, gaps)
    ex = c.events('helper_exit')
    assert ex[4]['level'] == 'WARNING' and ex[4]['kv']['exit_code'] == '2'
    ctx.note = f'gaps {[round(g, 2) for g in gaps]}'


def t_term_kill(ctx):
    """SIGTERM shutdown: helper ignoring TERM is KILLed after drain_timeout_ms + 2 s; cooperative helper exits at once."""
    c = ctx.cluster(script='S;R;ignoreterm;loop', conf='pg_connect.drain_timeout_ms = 1000').start()
    c.wait_ready()
    pid = c.helper_pids()[0]
    t0 = time.monotonic()
    c.stop('fast')
    took = time.monotonic() - t0
    st = c.events('helper_stopping')[0]
    ex = c.events('helper_exit')[-1]
    assert c.events('helper_term_timeout'), 'no KILL escalation logged'
    assert ex['kv'].get('signal') == '9', ex['line']
    waited = ex['ts'] - st['ts']
    assert 2.9 <= waited <= 4.0, f'KILL after {waited:.2f}s, expected ~3.0 (drain 1 s + 2 s)'
    assert st['kv']['timeout_ms'] == '3000'
    assert proc_state(pid) is None and f'helper reaped on shutdown pid={pid}' in c.logtext()
    assert not (c.data / 'postmaster.pid').exists()
    ctx.note = f'KILL after {waited:.2f}s; pg_ctl stop took {took:.2f}s'
    # A helper may reject a lower drain timeout along with a bad policy, so it keeps the longer allowance.
    e = ctx.cluster(name='lowered', script='S;R;ignoreterm;loop', conf='pg_connect.drain_timeout_ms = 3000').start()
    e.wait_ready()
    e.sql("ALTER SYSTEM SET pg_connect.drain_timeout_ms = 1")
    e.sql('SELECT pg_reload_conf()')
    wait_until(lambda: e.updates() == 1, 5, 'update')
    e.stop('fast')
    assert e.events('helper_stopping')[0]['kv']['timeout_ms'] == '5000', e.events('helper_stopping')[0]['line']
    waited = e.events('helper_exit')[-1]['ts'] - e.events('helper_stopping')[0]['ts']
    assert 4.9 <= waited <= 6.0, f'KILL after {waited:.2f}s, expected ~5.0'
    # Cooperative helper.
    d = ctx.cluster(name='coop', script='S;R;loop').start()
    d.wait_ready()
    pid = d.helper_pids()[0]
    t0 = time.monotonic()
    d.stop('fast')
    assert time.monotonic() - t0 < 5
    ex = d.events('helper_exit')[-1]
    assert ex['kv'].get('exit_code') == '0' and not d.events('helper_term_timeout'), ex['line']
    assert proc_state(pid) is None and f'helper reaped on shutdown pid={pid}' in d.logtext()
    assert (d.hup_out.parent / 'hup.out.term').exists(), 'helper never saw SIGTERM'


def t_flood(ctx):
    """A flooding helper cannot starve the supervisor: a reload gets through, shutdown completes, log stays bounded."""
    c = ctx.cluster(script='S;R;flood:20000;loop').start()
    c.signal_worker(signal.SIGHUP)
    wait_until(lambda: c.hup_out.exists() and 'hup' in c.hup_out.read_text(), 5, 'reload during flood')
    time.sleep(1.5)
    n_lines = len(c.logtext().splitlines())
    assert n_lines < 40, f'log grew to {n_lines} lines'
    pid = c.helper_pids()[0]
    t0 = time.monotonic()
    c.stop('fast')
    assert time.monotonic() - t0 < 8
    assert proc_state(pid) is None
    ctx.note = f'log lines {n_lines}; events: ' + ','.join(sorted({e["kv"].get("reason", e["event"]) for e in c.events() if e['event'] == 'status_unavailable'}))


def t_drop_extension(ctx):
    """DROP EXTENSION leaves the worker and helper running (as in pg-iroh); recreate works."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    w, h = c.worker(), c.helper_pids()
    c.sql('DROP EXTENSION pg_connect')
    time.sleep(1.2)
    assert alive(w) and alive(h[0]) and c.helper_pids() == h and len(c.events('child_forked')) == 1
    assert c.sql("SELECT count(*) FROM pg_proc WHERE proname LIKE 'pg_connect_%'") == '0'
    c.sql('CREATE EXTENSION pg_connect')
    assert c.ready() and c.worker() == w


def t_disabled(ctx):
    """enabled=off: no worker, no helper, SQL inert; bad combinations are not validated."""
    c = ctx.cluster(enabled=False, conf="pg_connect.key_file = '/a'\npg_connect.grant_file = '/b'").start()
    time.sleep(1.0)
    assert not c.ready()
    r = c.row()
    assert r['stale'] is True and r['generation'] is None and r['state'] is None, r
    assert 'pg_connect started' not in c.logtext() and not c.events()
    pm = c.postmaster()
    titles = [cmdline(k) for k in children(pm)]
    assert not any('pg_connect' in t for t in titles), titles
    assert c.sql('SHOW pg_connect.enabled') == 'off'


def status(c):
    return c.row('SELECT * FROM pg_connect_status()')


def sql_error(c, q, want, **kw):
    p = c.sql(q, check=False, **kw)
    assert p.returncode != 0 and want in p.stderr, (q, p.stderr)


def t_sql_setup(ctx):
    """The SQL functions set up, change and stop the tunnel; changes apply at commit; the key stays hidden."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop').start()
    wait_until(lambda: status(c)['state'] == 'not_configured', 5, 'not_configured after CREATE EXTENSION')
    assert status(c)['mode'] == 'sql' and 'pg_connect_public_key' in status(c)['detail']
    sql_error(c, 'SELECT pg_connect_start()', "isn't set up yet")
    pub = c.sql('SELECT pg_connect_public_key()')
    assert re.fullmatch('[0-9a-f]{64}', pub) and c.sql('SELECT pg_connect_public_key()') == pub
    sql_error(c, "SELECT pg_connect_configure('gw example', 'ns/vpc')", 'invalid authority')
    sql_error(c, "SELECT pg_connect_configure('gw.example:443', 'vpc')", 'invalid vpc')
    sql_error(c, "SELECT pg_connect_configure('', 'ns/vpc')", "can't be empty")
    sql_error(c, 'SELECT pg_connect_configure(require_tls => false)', 'authority and vpc are required')
    sql_error(c, "SELECT pg_connect_configure('gw.example:443')", 'authority and vpc are required')
    c.sql("SELECT pg_connect_configure('gw.example:443', 'ns/vpc')")
    assert c.sql("SELECT pg_connect_allow('fd20::/64')") == '127.0.1.17'
    assert c.sql("SELECT pg_connect_allow('fd21::/64', '127.0.1.40')") == '127.0.1.40'
    assert c.sql("SELECT pg_connect_allow('fd22::/64')") == '127.0.1.41', 'past the explicit 127.0.1.40'
    assert c.sql("SELECT pg_connect_allow('fd20::/64')") == '127.0.1.17', 'a second allow keeps the source'
    sql_error(c, "SELECT pg_connect_allow('10.0.0.0/8')", 'not an IPv6 prefix')
    sql_error(c, "SELECT pg_connect_allow('::ffff:0:0/96')", 'IPv4 address in IPv6 form')
    sql_error(c, "SELECT pg_connect_allow('fd23::/64', '127.0.0.1')", 'must not be 127.0.0.1')
    sql_error(c, "SELECT pg_connect_allow('fd23::/64', '10.0.0.1')", '127.0.0.0/8')
    wait_until(lambda: status(c)['state'] == 'stopped', 5, 'stopped before start')
    assert not c.helper_pids()

    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    assert status(c) == {'mode': 'sql', 'state': 'ready', 'detail': None}, status(c)
    settings = parse_facts(wait_facts(c, 1))[-1]['settings']
    key = [x for x in settings if x.startswith('key=')]
    assert len(key) == 1 and re.fullmatch('key=[0-9a-f]{64}', key[0]), settings
    assert 'authority=gw.example:443' in settings and 'vpc=ns/vpc' in settings, settings
    text = [x for x in settings if x.startswith('policy-text=')][0]
    for rule in ('fd20::/64 127.0.1.17', 'fd21::/64 127.0.1.40', 'fd22::/64 127.0.1.41'):
        assert rule in text, (rule, text)
    assert not any(x.startswith(('policy=', 'key-file=')) for x in settings), settings
    assert settings[-1] == 'require-tls=on', 'the TLS check is on by default'
    pid = c.helper_pids()[0]

    # The TLS check changes on the running helper; NULL arguments keep the gateway.
    c.sql('SELECT pg_connect_configure(require_tls => false)')
    wait_until(lambda: c.updates() == 1, 5, 'live update for require_tls')
    sent = c.hup_out.read_text().splitlines()
    assert sent[-1] == 'SET require-tls=off' and 'SET authority=gw.example:443' in sent, sent
    c.sql("SELECT pg_connect_configure(vpc => 'ns/vpc')")
    time.sleep(1)
    assert c.updates() == 1, 'an unchanged setup sends nothing'
    c.sql('SELECT pg_connect_configure(require_tls => true)')
    wait_until(lambda: c.updates() == 2, 5, 'live update back to require_tls')
    assert c.hup_out.read_text().splitlines()[-1] == 'SET require-tls=on' and c.helper_pids() == [pid]
    c.hup_out.unlink()

    # Peers change while sessions stay open; a rolled-back change sends nothing.
    assert c.sql("SELECT pg_connect_allow('fd24::/64')") == '127.0.1.42'
    wait_until(lambda: c.updates() == 1, 5, 'live update')
    assert 'fd24::/64 127.0.1.42' in c.hup_out.read_text()
    assert c.sql("SELECT pg_connect_deny('fd24::/64')") == 't' and c.sql("SELECT pg_connect_deny('fd24::/64')") == 'f'
    wait_until(lambda: c.updates() == 2, 5, 'live update after deny')
    # One statement sees its own earlier changes. A denied peer's address is never handed out again.
    assert c.sql("SELECT pg_connect_deny('fd22::/64') || ',' || pg_connect_deny('fd22::/64') || ',' || "
                 "host(pg_connect_allow('fd22::/64')) || ',' || host(pg_connect_allow('fd22::/64'))") == 'true,false,127.0.1.43,127.0.1.43'
    assert c.sql("SELECT pg_connect_allow('fd26::/64', '127.0.1.42')") == '127.0.1.42', 'deliberate reuse'
    assert c.sql("SELECT pg_connect_deny('fd26::/64')") == 't'
    time.sleep(1)
    n = c.updates()
    c.sql("BEGIN; SELECT pg_connect_allow('fd25::/64'); ROLLBACK")
    time.sleep(1)
    assert c.updates() == n and c.helper_pids() == [pid]
    assert c.sql("SELECT string_agg(prefix || ' ' || host(source), ',' ORDER BY source) FROM pg_connect_peers()") \
        == 'fd20::/64 127.0.1.17,fd21::/64 127.0.1.40,fd22::/64 127.0.1.43', c.sql('SELECT * FROM pg_connect_peers()')

    # Nobody reads the tables directly, not even pg_read_all_data; no one but a superuser runs the functions.
    c.sql('CREATE ROLE pgc_reader LOGIN IN ROLE pg_read_all_data')
    assert c.sql('SELECT count(*) FROM pgconnect.settings', user='pgc_reader') == '0'
    assert c.sql('SELECT count(*) FROM pgconnect.peers', user='pgc_reader') == '0'
    for f in ('pg_connect_public_key()', 'pg_connect_peers()', 'pg_connect_status()'):
        sql_error(c, f'SELECT * FROM {f}', 'permission denied', user='pgc_reader')
    sql_error(c, "INSERT INTO pgconnect.peers VALUES ('fd30::/64', '127.0.1.99')", 'permission denied', user='pgc_reader')
    c.sql('ANALYZE pgconnect.settings')
    assert c.sql("SELECT count(*) FROM pg_stats WHERE schemaname = 'pgconnect' AND attname LIKE '%key'") == '0'

    # Only another database: the functions refuse.
    c.sql('CREATE DATABASE other')
    c.sql('CREATE EXTENSION pg_connect', db='other')
    sql_error(c, 'SELECT pg_connect_public_key()', 'is set up in database "postgres"', db='other')

    # A new key: the first step changes nothing, the second switches with a quick drain.
    new = c.sql('SELECT pg_connect_rotate_key()')
    assert new != pub and c.sql('SELECT pg_connect_rotate_key()') == new and c.sql('SELECT pg_connect_public_key()') == pub
    time.sleep(1)
    assert c.helper_pids() == [pid] and c.updates() == n
    assert c.sql('SELECT pg_connect_rotate_key(true)') == new and c.sql('SELECT pg_connect_public_key()') == new
    wait_until(lambda: len(c.helper_pids()) == 2, 10, 'helper with the new key')
    c.wait_ready()
    assert c.hup_out.with_suffix('.out.term').read_text().splitlines() == ['int'], 'a replaced helper drains quickly'
    sql_error(c, 'SELECT pg_connect_rotate_key(true)', 'no new device key')

    # Stop; start again; a server restart keeps the tunnel started.
    c.sql('SELECT pg_connect_stop()')
    wait_until(lambda: status(c)['state'] == 'stopped', 10, 'stopped')
    assert not c.ready() and c.hup_out.with_suffix('.out.term').read_text().splitlines() == ['int', 'term']
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    assert c.stop().returncode == 0
    c.start_existing()
    c.wait_ready(15)

    # DROP EXTENSION stops the tunnel.
    c.sql('DROP EXTENSION pg_connect')
    pid = c.helper_pids()[-1]
    wait_until(lambda: status_any(c)['state'] == 'not_installed', 10, 'not_installed')
    assert not alive(pid)
    c.assert_no_zombies()


ADMIN_FUNCTIONS = ('pg_connect_public_key()', 'pg_connect_registration(text, text, text, text, text)',
                   'pg_connect_configure(text, text, boolean)', 'pg_connect_configure_from(jsonb)',
                   'pg_connect_allow(cidr, inet)', 'pg_connect_deny(cidr)', 'pg_connect_peers()',
                   'pg_connect_start()', 'pg_connect_stop()', 'pg_connect_rotate_key(boolean)', 'pg_connect_status()')
CONTRACT = Path('/repo/test/contract')


def contract(name):
    return json.loads((CONTRACT / name).read_text())


def literal(v):
    return "'" + v.replace("'", "''") + "'"


def manifests(text):
    docs = text.split('\n---\n')
    return [json.loads(d) for d in docs]


def t_sql_revoked_hint(ctx):
    """Exit 3 with a new key waiting: pg_connect_status() says to apply it; without one it doesn't."""
    c = ctx.cluster(sql_mode=True, script='S;exit:3').start()
    c.sql('SELECT pg_connect_public_key()')
    c.sql("SELECT pg_connect_configure('gw.example:443', 'ns/vpc')")
    c.sql('SELECT pg_connect_start()')
    wait_until(lambda: 'credential_revoked' in (status(c)['detail'] or ''), 10, 'exit 3 in the status')
    assert 'rotate_key(true)' not in status(c)['detail'], status(c)
    new = c.sql('SELECT pg_connect_rotate_key()')
    wait_until(lambda: 'pg_connect_rotate_key(true)' in (status(c)['detail'] or ''), 20, 'the hint after the next exit')
    assert status(c)['state'] == 'retrying', status(c)
    c.set_script('S;R;loop')
    assert c.sql('SELECT pg_connect_rotate_key(true)') == new
    c.wait_ready(40)
    assert status(c) == {'mode': 'sql', 'state': 'ready', 'detail': None}, status(c)


def t_sql_delegate(ctx):
    """A role granted EXECUTE runs the tunnel; only a superuser picks a source or turns the TLS check off."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop').start()
    c.sql('CREATE ROLE pgc_admin LOGIN')
    c.sql(f"GRANT EXECUTE ON FUNCTION {', '.join(ADMIN_FUNCTIONS)} TO pgc_admin")
    a = {'user': 'pgc_admin'}
    pub = c.sql('SELECT pg_connect_public_key()', **a)
    objs = manifests(c.sql("SELECT pg_connect_registration('db1', 'gw1')", **a))
    assert objs[0]['spec']['publicKey'] == pub and objs[1]['spec']['gatewayRef'] == 'gw1', objs
    ready = contract('binding-ready.json')
    assert c.sql(f"SELECT pg_connect_configure_from({literal(json.dumps(ready['binding']))})", **a) \
        == ready['settings']['address']
    assert c.sql("SELECT pg_connect_allow('fd20::/64')", **a) == '127.0.1.17'
    sql_error(c, "SELECT pg_connect_allow('fd21::/64', '127.0.1.40')", 'only a superuser can choose the source', **a)
    sql_error(c, "SELECT pg_connect_allow('fd20::/64', '127.0.1.17')", 'only a superuser can choose the source', **a)
    sql_error(c, 'SELECT pg_connect_configure(require_tls => false)', 'only a superuser can turn off the TLS check', **a)
    c.sql('SELECT pg_connect_configure(require_tls => true)', **a)
    c.sql('SELECT pg_connect_start()', **a)
    c.wait_ready()
    settings = parse_facts(wait_facts(c, 1))[-1]['settings']
    assert f"authority={ready['settings']['authority']}" in settings and f"vpc={ready['settings']['vpc']}" in settings, settings
    assert settings[-1] == 'require-tls=on', settings
    assert status(c)['state'] == 'ready' and c.sql('SELECT count(*) FROM pg_connect_status()', **a) == '1'

    # A superuser's choices stand; the delegate can turn the TLS check back on, and can't read the tables.
    c.sql('SELECT pg_connect_configure(require_tls => false)')
    c.sql('SELECT pg_connect_configure(require_tls => false)', **a)
    c.sql('SELECT pg_connect_configure(require_tls => true)', **a)
    assert c.sql("SELECT pg_connect_allow('fd21::/64', '127.0.1.40')") == '127.0.1.40'
    assert c.sql("SELECT string_agg(host(source), ',' ORDER BY source) FROM pg_connect_peers()", **a) == '127.0.1.17,127.0.1.40'
    assert c.sql("SELECT pg_connect_deny('fd21::/64')", **a) == 't'
    for t in ('pgconnect.settings', 'pgconnect.peers'):
        sql_error(c, f'SELECT * FROM {t}', 'permission denied', **a)

    # Rotation: register the new key under a new name, then switch.
    new = c.sql('SELECT pg_connect_rotate_key()', **a)
    objs = manifests(c.sql("SELECT pg_connect_registration('db1-b', 'gw1', public_key => pg_connect_rotate_key())", **a))
    assert new != pub and objs[0]['spec']['publicKey'] == new and objs[0]['metadata']['name'] == 'db1-b', objs
    assert c.sql('SELECT pg_connect_rotate_key(true)', **a) == new
    wait_until(lambda: len(c.helper_pids()) == 2, 10, 'helper with the new key')
    c.wait_ready()
    c.sql('SELECT pg_connect_stop()', **a)
    wait_until(lambda: status(c)['state'] == 'stopped', 10, 'stopped')

    # Broad roles without EXECUTE get nothing.
    c.sql('CREATE ROLE pgc_writer LOGIN IN ROLE pg_write_all_data, pg_read_all_data')
    for f in ('pg_connect_public_key()', "pg_connect_registration('db2', 'gw1')", 'pg_connect_start()'):
        sql_error(c, f'SELECT {f}', 'permission denied', user='pgc_writer')
    c.assert_no_zombies()


def t_sql_registration(ctx):
    """pg_connect_registration() makes the objects register makes; pg_connect_configure_from() takes only a current Ready binding."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop').start()
    reg = contract('registration.json')
    args = ', '.join(f'{k} => {literal(v)}' for k, v in reg['args'].items())
    text = c.sql(f'SELECT pg_connect_registration({args})')
    assert manifests(text) == reg['objects'], text
    # Without public_key it registers the device key, creating it on first use.
    objs = manifests(c.sql("SELECT pg_connect_registration('db1', 'gw1')"))
    assert objs[0]['spec']['publicKey'] == c.sql('SELECT pg_connect_public_key()')
    assert objs[1]['metadata']['namespace'] == 'default' and objs[1]['spec']['networkRef'] == 'default'
    for bad, want in (("'DB1', 'gw1'", 'invalid name'), ("'db1', 'gw_1'", 'invalid gateway'), ("'db1', NULL", 'invalid gateway'),
                      ("'db1', 'gw1', network => '-x'", 'invalid network'), ("'db1', 'gw1', namespace => ''", 'invalid namespace'),
                      ("'db1', 'gw1', public_key => 'ABC'", 'invalid public_key')):
        sql_error(c, f'SELECT pg_connect_registration({bad})', want)

    ready = contract('binding-ready.json')

    def configure_from(b):
        return f'SELECT pg_connect_configure_from({literal(json.dumps(b))})'

    def variant(change):
        b = json.loads(json.dumps(ready['binding']))
        change(b)
        return b

    def change(b, path, value):
        doc = b
        for k in path[:-1]:
            doc = doc[k]
        if value is None:
            doc.pop(path[-1])
        else:
            doc[path[-1]] = value

    # The same changes register refuses and accepts (helper/internal/enroll TestBindingChangesContract).
    changes = contract('binding-changes.json')
    assert changes['invalid'] and changes['valid']
    for x in changes['invalid']:
        sql_error(c, configure_from(variant(lambda b: change(b, x['path'], x['value']))), x['sql_error'])
    sql_error(c, configure_from(variant(lambda b: b.update(kind='Connector'))), 'not a ConnectNetworkBinding')
    sql_error(c, configure_from([ready['binding']]), 'not a ConnectNetworkBinding')
    sql_error(c, configure_from(variant(lambda b: b['status'].update(conditions=[
        {'type': 'Ready', 'status': 'False', 'reason': 'Pending', 'message': 'waiting for the gateway'}]))), 'waiting for the gateway')
    for x in changes['valid']:
        assert c.sql(configure_from(variant(lambda b: change(b, x['path'], x['value'])))) == x.get('address', ready['settings']['address']), x
        assert c.sql("SELECT count(*) FROM pg_connect_status()") == '1'
    # pg_connect_configure() itself checks the gateway the way the helper does.
    for bad in ('gw.example/path', 'gw.example:65536', 'gw.example:0', 'user@gw', '[fd00::1', ':443'):
        sql_error(c, f"SELECT pg_connect_configure({literal(bad)}, 'ns/vpc')", 'invalid authority')
    c.sql('DROP EXTENSION pg_connect')
    c.sql('CREATE EXTENSION pg_connect')
    c.sql('SELECT pg_connect_public_key()')
    sql_error(c, 'SELECT pg_connect_start()', "isn't set up yet")
    # The Ready condition's observedGeneration counts when the status's own lags.
    b = variant(lambda b: (b['metadata'].update(generation=3), b['status']['conditions'][0].update(observedGeneration=3)))
    assert c.sql(configure_from(b)) == ready['settings']['address']
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    settings = parse_facts(wait_facts(c, 1))[-1]['settings']
    assert f"authority={ready['settings']['authority']}" in settings and f"vpc={ready['settings']['vpc']}" in settings, settings
    pid = c.helper_pids()
    sql_error(c, configure_from(variant(lambda b: change(b, ['status', 'transport', 'authority'], 'gw.example/path'))),
              'invalid authority')
    time.sleep(1)
    assert c.helper_pids() == pid and c.ready(), 'a refused binding leaves the running helper alone'


def status_any(c):
    """pg_connect_status() without the extension: load the library function directly."""
    c.sql("CREATE OR REPLACE FUNCTION public.pgc_status(OUT mode text, OUT state text, OUT detail text) "
          "AS '$libdir/pg_connect', 'pg_connect_status' LANGUAGE C")
    return c.row('SELECT * FROM public.pgc_status()')


def t_sql_database(ctx):
    """The supervisor holds no database connection: the setup database can be copied, dropped and created again, and a missing one is a status, not a restart loop."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop', create_ext=False, conf="pg_connect.database = 'pgc'").start()
    wait_until(lambda: status_any(c)['state'] == 'no_database', 10, 'no_database')
    assert 'Database "pgc" does not exist' in status_any(c)['detail'], status_any(c)
    w = c.worker()
    time.sleep(3)
    assert c.worker() == w and alive(w), 'the supervisor keeps running'
    missing = lambda: c.logtext().count('database "pgc" does not exist')
    tries = missing()
    assert 1 <= tries <= 2, f'{tries} reads of a missing database'
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: missing() == tries + 1, 5, 'a reload reads again')

    c.sql('CREATE DATABASE pgc')
    wait_until(lambda: status_any(c)['state'] == 'not_installed', 10, 'not_installed after CREATE DATABASE')
    c.sql("CREATE EXTENSION pg_connect; SELECT pg_connect_public_key(); "
          "SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); SELECT pg_connect_start()", db='pgc')
    ready = lambda: status_any(c)['state'] == 'ready'
    wait_until(ready, 10, 'ready')
    pid = c.helper_pids()[-1]
    assert c.sql("SELECT count(*) FROM pg_stat_activity WHERE datname = 'pgc'") == '0', 'nothing stays connected'

    # A read that fails keeps the helper on the setup it has, and is tried again.
    c.sql('ALTER DATABASE pgc WITH ALLOW_CONNECTIONS false')
    wait_until(lambda: 'could not read its setup' in c.logtext(), 10, 'failed read')
    st = status_any(c)
    assert st['state'] == 'ready' and 'not currently accepting connections' in st['detail'], st
    # A reload doesn't wait out the retry delay. Allow connections behind the
    # supervisor's back, so that only the reload wakes it.
    failures = lambda: c.logtext().count('could not read its setup')
    wait_until(lambda: failures() >= 3, 10, 'three failed reads')
    c.sql("UPDATE pg_database SET datallowconn = true WHERE datname = 'pgc'")
    c.sql('SELECT pg_reload_conf()')
    wait_until(lambda: status_any(c)['detail'] is None, 2, 'read at once after a reload')
    assert c.helper_pids()[-1] == pid

    # A copy of the setup database, which needs no other session in it.
    c.sql('CREATE DATABASE copy TEMPLATE pgc')
    time.sleep(1)
    assert ready() and c.helper_pids()[-1] == pid

    # Dropping the setup database stops the tunnel; the supervisor stays. The log
    # settings don't matter: nothing about the missing database is logged.
    c.sql("ALTER SYSTEM SET log_min_messages = 'panic'")
    c.sql('SELECT pg_reload_conf()')
    c.sql('DROP DATABASE pgc')
    wait_until(lambda: status_any(c)['state'] == 'no_database', 10, 'no_database after DROP DATABASE')
    wait_until(lambda: not alive(pid), 10, 'helper stopped')
    c.sql('ALTER SYSTEM RESET log_min_messages')
    c.sql('SELECT pg_reload_conf()')
    assert c.worker() == w

    # Renaming the copy brings the setup back.
    c.sql('ALTER DATABASE copy RENAME TO pgc')
    wait_until(ready, 10, 'ready after the rename')
    assert c.worker() == w and len(c.helper_pids()) == 2
    c.assert_no_zombies()


def t_sql_reader_shm(ctx):
    """A reader that can't get shared memory leaves the supervisor and the helper running, and is tried again."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop', conf='dynamic_shared_memory_type = mmap').start()
    c.sql("SELECT pg_connect_public_key(); SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); SELECT pg_connect_start()")
    c.wait_ready()
    w, pid = c.worker(), c.helper_pids()[-1]
    shm = c.data / 'pg_dynshmem'
    shm.chmod(0o500)
    try:
        c.sql("SELECT pg_connect_allow('fd30::/64')")
        wait_until(lambda: 'Could not set up shared memory for a reader' in c.logtext(), 10, 'failed reader start')
        time.sleep(1.5)
        assert c.worker() == w and alive(w) and alive(pid) and c.ready()
        assert 'fd30::/64' not in (c.hup_out.read_text() if c.hup_out.exists() else '')
    finally:
        shm.chmod(0o700)
    wait_until(lambda: c.hup_out.exists() and 'fd30::/64' in c.hup_out.read_text(), 40, 'the retry applies the change')
    assert c.helper_pids()[-1] == pid
    c.assert_no_zombies()


def t_sql_autostart(ctx):
    """A restart or crash keeps the tunnel; a new timeline, another pg_connect.instance or autostart = off hold it until pg_connect_start()."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop', conf='wal_level = replica').start()
    c.sql("SELECT pg_connect_public_key(); SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); SELECT pg_connect_start()")
    c.wait_ready()

    def restart(mode='fast'):
        assert c.stop(mode).returncode == 0
        c.start_existing()

    def new_timeline():
        # Archive recovery with nothing to restore ends on a new timeline, as a point-in-time restore does.
        assert c.stop().returncode == 0
        signal_file = c.data / 'recovery.signal'
        signal_file.touch()
        shutil.chown(signal_file, 'postgres', 'postgres')
        c.start_existing()

    def held(want):
        wait_until(lambda: status(c)['state'] == 'held', 15, 'held')
        st = status(c)
        assert want in st['detail'], st
        assert not c.ready()

    def reload(setting):
        c.sql(f'ALTER SYSTEM SET {setting}')
        c.sql('SELECT pg_reload_conf()')

    with open(c.data / 'postgresql.conf', 'a') as f:
        f.write("restore_command = 'false'\n")
    restart()
    c.wait_ready(15)
    restart('immediate')
    c.wait_ready(15)

    # A restored copy: held until pg_connect_start() moves the tunnel here, which a restart then keeps.
    new_timeline()
    held('last ran on timeline 1, and this server is on timeline 2')
    assert 'event=held autostart=same_server' in c.logtext()
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    restart()
    c.wait_ready(15)

    # off: every server start needs pg_connect_start().
    reload("pg_connect.autostart = 'off'")
    held('pg_connect.autostart is off')
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    restart()
    held('pg_connect.autostart is off')
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    restart('immediate')
    held('pg_connect.autostart is off')
    # always: any server with this data starts, even on a new timeline.
    reload("pg_connect.autostart = 'always'")
    c.wait_ready()
    new_timeline()
    c.wait_ready(15)

    # With an instance, the name decides: a failover with the same name starts, a copy with another name doesn't.
    reload('pg_connect.autostart = DEFAULT')
    reload("pg_connect.instance = 'a'")
    held("last ran with pg_connect.instance '', and this server has 'a'")
    c.sql('SELECT pg_connect_start()')
    c.wait_ready()
    new_timeline()
    c.wait_ready(15)
    c.sql("ALTER SYSTEM SET pg_connect.instance = 'b'")
    restart()
    held("last ran with pg_connect.instance 'a', and this server has 'b'")
    p = c.sql("ALTER SYSTEM SET pg_connect.instance = 'a b'", check=False)
    assert p.returncode != 0 and 'Use up to 63 letters' in p.stderr, p.stderr
    c.assert_no_zombies()


def t_sql_replaced_setup(ctx):
    """Starting one setup never lets another start: a saved setup database renamed back into place stays held."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop', create_ext=False,
                    conf="pg_connect.database = 'pgc'\npg_connect.instance = 'prod'").start()
    state = lambda: status_any(c)['state']

    def set_up():
        c.sql('CREATE DATABASE pgc')
        c.sql("CREATE EXTENSION pg_connect; SELECT pg_connect_public_key(); "
              "SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); SELECT pg_connect_start()", db='pgc')
        wait_until(lambda: state() == 'ready', 10, 'ready')

    def rename(old, new):
        # A reader may still be connected for a moment.
        wait_until(lambda: c.sql(f'ALTER DATABASE {old} RENAME TO {new}', check=False).returncode == 0, 10, f'rename {old}')

    def restart(setting):
        c.sql(f'ALTER SYSTEM SET {setting}')
        assert c.stop().returncode == 0
        c.start_existing()

    def swap_back():
        # Start a new setup on this server, then put the saved one back in its place.
        set_up()
        c.sql('DROP DATABASE pgc')
        rename('saved', 'pgc')

    # same_server: the instance recorded in the saved setup decides.
    set_up()
    rename('pgc', 'saved')
    wait_until(lambda: state() == 'no_database', 10, 'no_database')
    restart("pg_connect.instance = 'dev'")
    swap_back()
    wait_until(lambda: state() == 'held', 10, 'held')
    st = status_any(c)
    assert "last ran with pg_connect.instance 'prod', and this server has 'dev'" in st['detail'], st

    # off: a start since this server started counts only for the setup it ran in.
    c.sql('SELECT pg_connect_start()', db='pgc')
    wait_until(lambda: state() == 'ready', 10, 'ready')
    rename('pgc', 'saved')
    restart("pg_connect.autostart = 'off'")
    swap_back()
    wait_until(lambda: state() == 'held', 10, 'held')
    assert 'pg_connect.autostart is off' in status_any(c)['detail']
    c.sql('SELECT pg_connect_start()', db='pgc')
    wait_until(lambda: state() == 'ready', 10, 'ready after pg_connect_start()')
    c.assert_no_zombies()


def t_sql_park(ctx):
    """A replaced session parks the SQL setup; peer changes don't resume it; pg_connect_start() does. A key the helper can't make fails cleanly."""
    c = ctx.cluster(sql_mode=True, script='S;R;exit:4', conf='max_prepared_transactions = 2').start()
    (c.dir / 'keygen.fail').touch()
    sql_error(c, 'SELECT pg_connect_public_key()', 'did not create a key')
    (c.dir / 'keygen.fail').unlink()
    c.sql("SELECT pg_connect_public_key(); SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); "
          "SELECT pg_connect_allow('fd20::/64'); SELECT pg_connect_start()")
    wait_until(lambda: status(c)['state'] == 'parked', 10, 'parked')
    assert 'pg_connect_start()' in status(c)['detail']
    c.set_script('S;R;loop')
    c.sql("SELECT pg_connect_allow('fd21::/64')")
    # A start that a savepoint took back doesn't unpark.
    c.sql("BEGIN; SAVEPOINT a; SELECT pg_connect_start(); ROLLBACK TO a; COMMIT")
    time.sleep(1.5)
    assert status(c)['state'] == 'parked' and len(c.helper_pids()) == 1
    # A stop that a savepoint took back doesn't cancel the start before it.
    c.sql("BEGIN; SELECT pg_connect_start(); SAVEPOINT a; SELECT pg_connect_stop(); ROLLBACK TO a; COMMIT")
    c.wait_ready()
    assert len(c.helper_pids()) == 2
    # A change can't be prepared: COMMIT PREPARED would tell the worker nothing.
    sql_error(c, "BEGIN; SELECT pg_connect_allow('fd22::/64'); PREPARE TRANSACTION 'x'",
              'cannot PREPARE a transaction that changed the pg_connect setup')
    sql_error(c, "BEGIN; DROP EXTENSION pg_connect; PREPARE TRANSACTION 'y'",
              'cannot PREPARE a transaction that changed the pg_connect setup')
    # Other extensions can still be prepared.
    c.sql("BEGIN; CREATE EXTENSION citext; PREPARE TRANSACTION 'z'")
    c.sql("COMMIT PREPARED 'z'")
    assert c.sql("SELECT count(*) FROM pg_prepared_xacts") == '0' and c.ready()


def t_sql_logical(ctx):
    """With a FOR ALL TABLES publication, every function works and logical decoding never sees a key or a peer."""
    c = ctx.cluster(sql_mode=True, script='S;R;loop',
                    conf='wal_level = logical\nmax_wal_senders = 2\nmax_replication_slots = 2').start()
    c.sql('CREATE PUBLICATION everything FOR ALL TABLES')
    c.sql("SELECT pg_create_logical_replication_slot('s', 'test_decoding')")
    c.sql("SELECT pg_connect_public_key(); SELECT pg_connect_configure('gw.example:443', 'ns/vpc'); "
          "SELECT pg_connect_allow('fd20::/64'); SELECT pg_connect_allow('fd21::/64'); SELECT pg_connect_deny('fd21::/64'); "
          "SELECT pg_connect_rotate_key(); SELECT pg_connect_rotate_key(true); SELECT pg_connect_start(); SELECT pg_connect_stop()")
    seed = c.sql('SELECT private_key FROM pgconnect.settings')
    pub = c.sql('SELECT pg_connect_public_key()')
    changes = c.sql("SELECT coalesce(string_agg(data, E'\\n'), '') FROM pg_logical_slot_get_changes('s', NULL, NULL)")
    assert len(seed) == 64 and seed not in changes and pub not in changes, changes
    assert 'fd20' not in changes and 'gw.example' not in changes and 'INSERT' not in changes, changes
    c.sql('SELECT pg_drop_replication_slot(\'s\')')
    ctx.note = f'{changes.count(chr(10)) + 1 if changes else 0} decoded lines, none with setup data'


CONFIG_ERRORS = [
    ("pg_connect.key_file = '/k'\npg_connect.grant_file = '/g'", 'exactly one of pg_connect.key_file'),
    ('__nokey__', 'exactly one of pg_connect.key_file'),
    ("pg_connect.authority = ''", 'pg_connect.authority must be set'),
    ("pg_connect.authority = 'gw.example/path'", 'with no scheme, path, user or query'),
    ("pg_connect.authority = 'gw.example:70000'", 'The port must be a number from 1 to 65535'),
    ("pg_connect.vpc = ''", 'pg_connect.vpc must be set'),
    ("pg_connect.helper_path = 'fake_helper'", 'Use an absolute path'),
    ("pg_connect.key_file = 'key'", 'Use an absolute path'),
    ("pg_connect.grant_file = 'g'", 'Use an absolute path'),
    ("pg_connect.ca_file = 'ca'", 'Use an absolute path'),
    ("pg_connect.policy_file = ''", 'policy_file must be an absolute path'),
    ("pg_connect.policy_file = 'policy'", 'Use an absolute path'),
    ("pg_connect.backend_address = '10.0.0.1:5432'", 'IPv4 loopback'),
    ("pg_connect.backend_address = '127.0.0.1'", 'IPv4 loopback'),
    ("pg_connect.backend_address = '127.0.0.1:0'", 'IPv4 loopback'),
    ("pg_connect.backend_address = '127.0.0.1:70000'", 'IPv4 loopback'),
    ("pg_connect.backend_address = 'localhost:5432'", 'IPv4 loopback'),
    ("pg_connect.backend_address = '127.0.0.01:5432'", 'IPv4 loopback'),
    ("pg_connect.backend_address = '[::1]:5432'", 'IPv4 loopback'),
    ('pg_connect.max_connections = 0', 'Valid values are'), ('pg_connect.max_connections = 1025', 'Valid values are'),
    ('pg_connect.max_pending = 0', 'Valid values are'), ('pg_connect.max_connections_per_peer = 1025', 'Valid values are'),
    ('pg_connect.setup_timeout_ms = 0', 'Valid values are'), ('pg_connect.drain_timeout_ms = 120001', 'Valid values are'),
    ('pg_connect.keepalive_ms = 0', 'Valid values are'),
    ('pg_connect.keepalive_ms = 999', 'Valid values are'),
    ('pg_connect.listen_port = 0', 'Valid values are'), ('pg_connect.listen_port = 65536', 'Valid values are'),
    ("pg_connect.http = 'h4'", 'invalid value for parameter "pg_connect.http"'),
    ("pg_connect.enabled = maybe", 'invalid value for parameter "pg_connect.enabled"'),
    ("pg_connect.sandbox = maybe", 'invalid value for parameter "pg_connect.sandbox"'),
    ("pg_connect.listen_port = abc", 'invalid value for parameter "pg_connect.listen_port"'),
    ("pg_connect.drain_timeout_ms = 5parsecs", 'invalid value for parameter "pg_connect.drain_timeout_ms"'),
    ("pg_connect.vpc = 'foo'", 'namespace/name'), ("pg_connect.vpc = 'a/b/c'", 'namespace/name'),
    ("pg_connect.vpc = '/x'", 'namespace/name'), ("pg_connect.vpc = 'x/'", 'namespace/name'),
    ("pg_connect.oauth_issuer = 'https://auth.example'", 'oauth_audience must be set when pg_connect.oauth_issuer is set'),
    ("pg_connect.oauth_issuer = 'http://auth.example'\npg_connect.oauth_audience = 'a'", 'Use an https URL'),
    ("pg_connect.oauth_issuer = 'auth.example'", 'Use an https URL'),
    ("pg_connect.oauth_issuer = 'https://auth.example/?x=1'", 'Use an https URL'),
    ("pg_connect.oauth_issuer = 'https://u@auth.example'", 'Use an https URL'),
    ("pg_connect.oauth_issuer = 'https://auth example'", 'whitespace'),
    ("pg_connect.oauth_audience = 'db'", 'require pg_connect.oauth_issuer'),
    ("pg_connect.oauth_identity_claim = 'sub'", 'require pg_connect.oauth_issuer'),
    ("pg_connect.oauth_ca_file = '/x'", 'require pg_connect.oauth_issuer'),
    ("pg_connect.oauth_issuer = 'https://a.example'\npg_connect.oauth_audience = 'a b'", 'whitespace'),
    ("pg_connect.oauth_issuer = 'https://a.example'\npg_connect.oauth_audience = 'a'\npg_connect.oauth_identity_claim = 'name'", 'Use email or sub'),
    ("pg_connect.oauth_issuer = 'https://a.example'\npg_connect.oauth_audience = 'a'\npg_connect.oauth_ca_file = 'ca.pem'", 'Use an absolute path'),
    ("pg_connect.oauth_socket = 'rel.sock'", 'Use an absolute path'),
    ("pg_connect.oauth_socket = '/" + 'a' * 120 + "'", '107 bytes'),
    ('pg_connect.oauth_timeout_ms = 49', 'Valid values are'), ('pg_connect.oauth_timeout_ms = 60001', 'Valid values are'),
    ('pg_connect.oauth_timeout_ms = soon', 'invalid value for parameter "pg_connect.oauth_timeout_ms"'),
    ("pg_connect.authority = 'a b'", 'whitespace'), ("pg_connect.endpoint = 'a\\tb'", 'whitespace'),
]


def t_config_errors(ctx):
    """Misconfiguration is refused at server start with a precise message."""
    bad = []
    for i, (conf, msg) in enumerate(CONFIG_ERRORS):
        c = ctx.cluster(name=f'cfg{i}', key=(conf != '__nokey__'), conf='' if conf == '__nokey__' else conf)
        # Later assignments override the defaults written by the constructor.
        p = c.try_start()
        text = c.logtext() + p.stdout + p.stderr
        if p.returncode == 0 or msg not in text:
            bad.append(f'{conf!r}: rc={p.returncode} wanted {msg!r}; got {text.strip()[-300:]!r}')
        c.destroy()
        ctx.clusters.remove(c)
    assert not bad, '\n'.join(bad)
    ctx.note = f'{len(CONFIG_ERRORS)} configurations rejected'


def t_guc_access(ctx):
    """GUCs are superuser-only and not settable per session; only two need a restart; the prefix is reserved."""
    c = ctx.cluster(script='S;R;loop').start()
    assert c.sql('SHOW pg_connect.listen_port') == '5432'
    c.sql('CREATE ROLE pgc_plain LOGIN')
    p = c.sql('SHOW pg_connect.helper_path', user='pgc_plain', check=False)
    assert p.returncode != 0 and ('permission denied' in p.stderr or 'must be superuser' in p.stderr), p.stderr
    p = c.sql("SET pg_connect.helper_path = '/x'", check=False)
    assert p.returncode != 0 and 'cannot be changed without restarting' in p.stderr, p.stderr
    p = c.sql("SET pg_connect.vpc = 'a/b'", check=False)
    assert p.returncode != 0 and 'cannot be changed now' in p.stderr, p.stderr
    assert c.sql("SELECT string_agg(name, ',' ORDER BY name) FROM pg_settings WHERE name LIKE 'pg\\_connect.%' AND context <> 'sighup'") \
        == 'pg_connect.database,pg_connect.enabled,pg_connect.helper_path'
    p = c.sql('SET pg_connect.bogus = 1', check=False)
    assert p.returncode != 0 and 'invalid configuration parameter name' in p.stderr, p.stderr
    p = c.sql('SELECT pg_connect_ready()', user='pgc_plain', check=False)
    assert p.returncode != 0 and 'permission denied' in p.stderr
    for f in ('pg_connect_stats()', 'pg_connect_resources()'):
        p = c.sql(f'SELECT * FROM {f}', user='pgc_plain', check=False)
        assert p.returncode != 0 and 'permission denied' in p.stderr, (f, p.stderr)
    c.sql('GRANT EXECUTE ON FUNCTION pg_connect_resources() TO pgc_plain')
    assert c.sql('SELECT count(*) FROM pg_connect_resources()', user='pgc_plain') == '1'


def t_exec_checks(ctx):
    """Helper executable and data-file checks refuse the start (no fork), log the reason, and keep retrying."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    skipped = []

    def refused(label, reason, extra=None):
        before_forks = len(c.events('child_forked'))
        n = len(c.events('start_refused'))
        c.restart_helper(timeout=10)
        ev = c.events('start_refused')
        assert len(ev) > n and ev[-1]['kv']['reason'] == reason, f'{label}: {[e["line"] for e in ev[-1:]]}'
        if extra:
            assert extra in ev[-1]['line'], (label, ev[-1]['line'])
        assert len(c.events('child_forked')) == before_forks, f'{label}: helper was forked'
        assert not c.ready()

    def accepted(label):
        before = len(c.events('child_forked'))
        c.restart_helper()
        wait_until(lambda: len(c.events('child_forked')) >= before + 1, 5, label)
        c.wait_ready()

    h = c.helper
    for mode, label in ((0o775, 'group-writable'), (0o757, 'world-writable'), (0o644, 'not executable')):
        h.chmod(mode)
        refused(label, 'bad_helper')
    h.chmod(0o4755)
    refused('setuid', 'helper_setid')
    h.chmod(0o2755)
    refused('setgid', 'helper_setid')
    h.chmod(0o755)
    os.rename(h, str(h) + '.moved')
    refused('missing', 'bad_helper')
    os.rename(str(h) + '.moved', h)
    os.chown(h, 12345, 12345)
    refused('foreign owner', 'bad_helper')
    os.chown(h, 0, 0)
    accepted('root-owned helper')
    os.chown(h, int(sh('id', '-u', 'postgres').stdout), -1)
    try:
        # vfs_cap_data revision 2: magic_etc, permitted/inheritable word 0 = CAP_NET_BIND_SERVICE
        os.setxattr(h, 'security.capability', bytes.fromhex('01000002' + '00040000' + '00000000' + '00000000' + '00000000'))
        refused('file capability', 'helper_capabilities')
        os.removexattr(h, 'security.capability')
    except OSError as e:
        skipped.append(f'file capability: {e}')
    accepted('restored helper')
    k = c.keyf
    k.chmod(0o644)
    refused('key mode 0644', 'bad_file', 'file=key_file')
    k.chmod(0o400)
    refused('key mode 0400', 'bad_file')
    k.chmod(0o600)
    big = c.dir / 'big'
    big.write_bytes(b'x' * 65536)
    big.chmod(0o600)
    shutil.chown(big, 'postgres', 'postgres')
    real = c.dir / 'real'
    k.rename(real)
    k.symlink_to(real)
    refused('key symlink', 'bad_file')
    k.unlink()
    big.rename(k)
    refused('key 64 KiB', 'bad_file')
    k.unlink()
    refused('key missing', 'bad_file')
    real.rename(k)
    os.chown(k, 12345, 12345)
    refused('key foreign owner', 'bad_file')
    os.chown(k, int(sh('id', '-u', 'postgres').stdout), -1)
    accepted('restored key')
    p = c.control
    saved = p.read_text()
    p.rename(c.dir / 'policy.moved')
    refused('policy missing', 'bad_file', 'file=policy_file')
    p.symlink_to(c.dir / 'policy.moved')
    refused('policy symlink', 'bad_file')
    p.unlink()
    (c.dir / 'policy.moved').rename(p)
    assert p.read_text() == saved
    accepted('restored policy')
    # Refusals back off: a refused start schedules a retry with a growing delay.
    assert all(int(x) >= 1 for x in re.findall(r'retry in (\d+) seconds', c.logtext()))
    ctx.note = 'skipped: ' + '; '.join(skipped) if skipped else 'all checks ran'


def t_parent_death(ctx):
    """Worker SIGKILL: helper dies, crash recovery restarts everything and readiness returns. Postmaster SIGKILL: helper dies."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    h1, w1 = c.helper_pids()[0], c.worker()
    os.kill(w1, signal.SIGKILL)
    wait_until(lambda: not alive(h1), 3, 'helper dies with the worker (PDEATHSIG)')
    wait_until(lambda: len(c.helper_pids()) >= 2 and c.worker() != w1, 20, 'restarted worker and helper')
    wait_until(lambda: c.sql('SELECT pg_connect_ready()', check=False).stdout.strip() == 't', 20, 'ready after crash recovery')
    h2, pm = c.helper_pids()[-1], c.postmaster()
    assert h2 != h1
    os.kill(pm, signal.SIGKILL)
    wait_until(lambda: not alive(h2), 3, 'helper dies with postmaster death')
    w2 = c.worker()
    wait_until(lambda: not alive(w2), 5, 'worker exits on postmaster death')
    wait_until(lambda: not [p for p in Path('/proc').glob('[0-9]*') if str(c.dir) in cmdline(p.name)
                            and p.name != str(os.getpid())], 5, 'no survivors')


def t_wait_event(ctx):
    """Worker waits under a named event on PG17+ (generic Extension on 15/16); absent from pg_stat_activity."""
    c = ctx.cluster(script='S;R;loop')
    probe = c.dir / 'probe.so'
    inc = sh(f'{BIN}/pg_config', '--includedir-server').stdout.strip()
    sh('cc', '-shared', '-fPIC', '-Wall', f'-I{inc}', str(HERE / 'wait_event_probe.c'), '-o', str(probe))
    c.start()
    c.sql(f"CREATE FUNCTION test_worker_wait(integer) RETURNS text AS '{probe}', 'test_worker_wait' LANGUAGE C STRICT")
    c.wait_ready()
    w = c.worker()
    want = 'PgConnectSupervisorMain' if MAJOR >= 17 else 'Extension'
    assert c.sql(f'SELECT count(*) FROM pg_stat_activity WHERE pid={w}') == '0'
    wait_until(lambda: c.sql(f'SELECT test_worker_wait({w})') == want, 5, f'wait event {want}')
    if MAJOR >= 17:
        assert c.sql("SELECT count(*) FROM pg_wait_events WHERE type='Extension' AND name='PgConnectSupervisorMain'") == '1'
    ctx.note = f'PGPROC wait event = {want}'


def t_generation_log(ctx):
    """Lifecycle lines carry the generation; it equals the SQL generation and increases across restarts."""
    c = ctx.cluster(script='S;R;loop').start()
    c.wait_ready()
    gens = []
    for _ in range(3):
        wait_until(lambda: c.row()['generation'] is not None, 3, 'packet')
        gens.append(c.row()['generation'])
        c.restart_helper()
        c.wait_ready()
    assert gens == sorted(set(gens)) and len(gens) == 3, gens
    for e in c.events():
        if e['event'] in ('child_forked', 'helper_entered', 'listener_ready', 'helper_exit', 'helper_stopping'):
            assert 'generation' in e['kv'], e['line']


TESTS = {k[2:]: v for k, v in sorted(globals().items()) if k.startswith('t_')}
LONG = {'backoff_cap', 'backoff_reset'}


def run_one(name, golden):
    ctx = Ctx(name, golden)
    ctx.note = ''
    t0 = time.monotonic()
    status, msg = 'pass', ''
    try:
        TESTS[name](ctx)
    except Skip as e:
        status, msg = 'skip', str(e)
    except BaseException as e:
        status, msg = 'FAIL', ''.join(traceback.format_exception_only(type(e), e)) + '\n' + ''.join(traceback.format_tb(e.__traceback__)[-3:])
        for c in ctx.clusters:
            msg += f'\n--- {c.name} log tail ---\n' + '\n'.join(c.logtext().splitlines()[-25:])
    finally:
        ctx.close(keep_logs=True)
    return {'test': name, 'status': status, 'seconds': round(time.monotonic() - t0, 1), 'note': ctx.note, 'message': msg}


def main():
    global MAJOR, BIN, OUT
    ap = argparse.ArgumentParser()
    ap.add_argument('--major', type=int, required=True)
    ap.add_argument('--out', type=Path, default=Path('/out'))
    ap.add_argument('--only', nargs='*')
    ap.add_argument('--jobs', type=int, default=4)
    a = ap.parse_args()
    MAJOR, OUT = a.major, a.out
    BIN = f'/usr/lib/postgresql/{MAJOR}/bin'
    OUT.mkdir(parents=True, exist_ok=True)
    names = a.only or list(TESTS)
    unknown = [n for n in names if n not in TESTS]
    assert not unknown, unknown
    golden = HERE / 'pgcs0002-vector.hex'
    names.sort(key=lambda n: n not in LONG)         # long tests first
    results = []
    with cf.ThreadPoolExecutor(a.jobs) as ex:
        futs = [ex.submit(run_one, n, golden) for n in names]
        for f in cf.as_completed(futs):
            r = f.result()
            results.append(r)
            print(f"[PG{MAJOR}] {r['status']:4} {r['test']:20} {r['seconds']:6.1f}s {r['note']}", flush=True)
            if r['status'] == 'FAIL':
                print(r['message'], flush=True)
    results.sort(key=lambda r: r['test'])
    (OUT / 'results.json').write_text(json.dumps({'major': MAJOR, 'results': results}, indent=2) + '\n')
    bad = [r for r in results if r['status'] == 'FAIL']
    left = [z for z in zombies()]
    print(f'[PG{MAJOR}] {len(results) - len(bad)}/{len(results)} passed; leftover zombies: {left}')
    sys.exit(1 if bad else 0)


if __name__ == '__main__':
    main()
