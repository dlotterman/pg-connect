#!/usr/bin/env python3
"""Generate the fallback PGCS0001 golden vector from docs/helper-contract.md section 2.

Independent of the C code: the supervisor tests feed the hex through the fake
helper (word 1 patched to "now") and compare SQL output to the expectations
computed from the *words*. The shared vector in test/contract/ (written by the
helper agent) supersedes this one when present; the reviewer must cross-check
both against the contract. Run: python3 gen_vector.py [outdir]
"""
import json
import struct
import sys
from pathlib import Path

WORDS = [
    1,                      # 0 sequence
    1000,                   # 1 monotonic ms (patched by the test)
    2, 2,                   # 2 state fallback, 3 transport h2
    3,                      # 4 reconnects
    101, 102, 103, 104, 105,  # 5..9 tunnel pkts in/out, bytes in/out, dropped
    1,                      # 10 bound
    0xfd001234_5678abcd, 0x0000000000000042,   # 11,12 address fd00:1234:5678:abcd::42
    7,                      # 13 sessions open
    114, 115, 116, 117, 118, 119,                 # 14..19
    0xffffffffffffffff,     # 20 bytes peer->backend (u64 max)
    121, 122, 123, 124, 125, 126,                # 21..26
    0,                      # 27 reserved
]
assert len(WORDS) == 28
packet = b'PGCS0001' + b''.join(struct.pack('<Q', w) for w in WORDS)
assert len(packet) == 232

out = Path(sys.argv[1] if len(sys.argv) > 1 else Path(__file__).parent)
(out / 'pgcs0001-vector.hex').write_text(packet.hex() + '\n')
(out / 'pgcs0001-vector.json').write_text(json.dumps({
    'comment': 'fallback vector generated from the contract by test/supervisor/gen_vector.py; word 1 is patched to now by the test',
    'header': 'PGCS0001', 'words': WORDS,
    'expect': {'state': 'fallback', 'transport': 'h2', 'address': 'fd00:1234:5678:abcd::42',
               'bytes_peer_to_backend': str(WORDS[20])},
}, indent=2) + '\n')
