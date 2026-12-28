# Why bulk transfers stalled in the helper's TCP/IP stack

[Research notes](README.md) · [Documentation](../README.md)

Findings from December 28, 2026. They explain the stalled bulk copies from the
[soak test](../security.md#what-it-costs) and from `TestBulkStress`, and record
the two changes that came out of them. Most runs used the helper's in-memory
pair of gVisor stacks, with no tunnel: locally, and on four Datum Compute
instances (`datumcloud-d1-standard-2`). One comparison ran through Datum Connect.

**Summary.** Two gVisor behaviours combine. After a retransmission timeout,
gVisor's RACK loss detection puts the sender into SACK recovery, where it can
resend only about two segments per timeout. And gVisor's TCP user timeout counts
from a retransmission that may be minutes old, so the session ends silently,
without an RST. A 300 ms outage, shorter than a tunnel reconnect, was enough
to end a busy session. The helper now turns RACK off and enforces the user
timeout itself. Through Datum Connect, downloads took about as long with RACK
off, and none took the 33 s that one did with RACK on. Both behaviours are also
in gVisor from December 28, 2026.

## How the stall was found

A probe test (`helper/internal/netstack/stall_probe_test.go`, harness tag) keeps
gVisor's last TCP state for each endpoint, through `tcp.NewProtocolProbe`. When a
copy makes no progress for 30 s, it writes both ends' state, the sender's timers
(read by reflection), and the packet and TCP counters for the next 5 s. Set
`PGC_STRESS_PROBE=1` and `PGC_STRESS_CONTINUE=1` to run `TestBulkStress` with it.

Every stalled sender looked the same:

- In SACK recovery (`FastRecovery.Active`), with `cwnd=5` and `ssthresh=2`.
- Between 37 and 648 segments counted as outstanding, more than `cwnd`, so
  `sendData` sent nothing.
- The receiver's next expected byte equal to the sender's first unacknowledged
  byte, with an open window: the segments were lost, not held back.
- In 5 s: 25 retransmission timeouts, 25 slow-start retransmissions, 25 fast
  retransmissions, 25 entries into SACK recovery. About two segments of progress
  per 200 ms timeout.

On downloads, the server's endpoint had already gone from the stack when the
report ran: the session's 20 s user timeout had ended it, and the client heard
nothing.

## Cause 1: RACK re-enters recovery after a timeout

In gVisor's `sender.handleRcvdSegment`, when RACK finds a lost segment and the
sender isn't in fast recovery, it enters recovery. It doesn't check that the
loss is newer than the last timeout. The duplicate-ACK path does check:
`detectLoss` refuses until an ACK passes `FastRecovery.Last`, which the timeout
sets to the highest byte sent.

So after a timeout, the first ACK puts the sender back into SACK recovery. The
timeout has moved `writeNext` back to the first unacknowledged segment, and two
things then stop it:

- `rackControl.DoRecovery` resends only segments before `writeNext`, and there
  are none.
- `SetPipe` counts every segment up to `SndNxt` that isn't SACKed or marked lost
  as still in flight. After a whole window is lost, none is SACKed, so the pipe
  is larger than `cwnd`, and `sendData` sends nothing.

Only the next timeout moves the transfer. Upstream fixed part of this on
2026-12-08 (google/gvisor `e0e7737f4b`: RACK no longer lowers `ssthresh` again
after a timeout), but RACK still enters recovery, and the transfer still waits for
each timeout.

## Cause 2: the user timeout counts from a stale retransmission

gVisor checks `TCP_USER_TIMEOUT` in `retransmitTimerExpired`, from
`firstRetransmittedSegXmitTime`. It clears that time only when every byte sent has
been acknowledged (`SndUna == SndNxt`). A long transfer that always has data in
flight may never get there. A timeout more than the user timeout after the first
one then ends the session at once, even if the peer acknowledged everything in
between. gVisor sends no RST for this timeout, so the peer waits for its own.

Linux clears its `retrans_stamp` once no retransmitted segment is outstanding
(`tcp_retrans_stamp_cleanup` and the recovery exits in `net/ipv4/tcp_input.c`).

## Reproductions

`helper/internal/netstack/outage_test.go` (harness tag) runs a transfer that
never ends, with the helper's buffers, and drops every packet both ways for
300 ms.

| Test | RACK on (gVisor's default) | RACK off |
| --- | --- | --- |
| `TestOutageRecovery`: time for 1 MB after the outage, 20 s user timeout | Session ended by the user timeout after about 20 s, 5 of 6 runs; 13.4 s in the other. Same with gVisor from 2026-12-28. | 0.32 to 0.39 s, every run |
| `TestUserTimeoutAfterRecovery`: two outages 4 s apart, 3 s user timeout, 40 ms round trip | Session ended after the first outage | Passes at full speed. Under the race detector's slower timing, the second outage ended the session at once (cause 2), 2 of 2 runs, until the helper enforced the timeout itself. |

Set `PGC_RACK=1` to run them with RACK on.

## Under random loss

`TestBulkStress` with 0.1% loss each way, on four Compute instances in 25-round
batches:

| Buffers | Stack | RACK | Rounds | Stalls | Seconds per round |
| --- | --- | --- | --- | --- | --- |
| gVisor's default (up to 4 MiB) | as pinned | on | 1,575 | 48 | 0.87 to 1.18 |
| gVisor's default (up to 4 MiB) | from 2026-12-28 | on | 700 | 13 | 0.94 to 0.95 |
| gVisor's default (up to 4 MiB) | as pinned | off | 2,150 | 0 | 1.24 to 1.30 |
| gVisor's default (up to 4 MiB) | from 2026-12-28 | off | 1,450 | 0 | 1.11 to 1.13 |
| 1 MiB (the helper's) | as pinned | on | 2,025 | 0 | 0.90 to 0.97 |
| 1 MiB (the helper's) | as pinned | off | 950 | 0 | 1.06 to 1.08 |
| gVisor's default (up to 4 MiB) | as pinned | on, with the watchdog | 1,675 | 8, none ended the session | 1.94 to 2.57, every batch |
| 1 MiB (the helper's) | as pinned | on, with the watchdog | 3,750 | 0 | 0.93 to 1.01, every batch |

Seconds per round with RACK on count only batches without a stall, so they
flatter it. RACK off costs about 15 to 25% of bulk throughput under random loss
with gVisor's default buffers, and about 12 to 17% with the helper's, on this
link, where the round trip is microseconds and RACK's timing works best. It ends
the stalls. The last 850 and 950 rounds with RACK off ran the helper's watchdog
in place of gVisor's user timeout. In the last two rows, the watchdog kept every
stalled session open until it caught up.

With the helper's 1 MiB buffers, random loss at this rate didn't stall the
pinned stack, as on 2026-12-24 ([Connect at the end of December](connect-0.3.md)).
The soak's one stall in 482 copies, and the outage test above, show that the
helper's buffers don't protect it from a burst loss.

## Through Datum Connect

On 2026-12-28, the live test's payload stage ran eight times, alternating a
helper with RACK off and one with RACK on, both with the watchdog. The server was
on HTTP/3, and the client was `connectd tunnel`. Each run copied 8 MiB three
times each way. Times for server to client, where the helper sends:

| | RACK off | RACK on |
| --- | --- | --- |
| First four runs | 3.5 to 8.1 s, median 6.4 s | 2.8 to 5.3 s, median 3.2 s |
| Last four runs | 3.3 to 9.6 s, median 5.9 s | 3.5 to 33.4 s, median 7.6 s |
| Every copy that day, full live runs included | 13 copies: 3.3 to 9.6 s, median 6.2 s | 17 copies: 2.8 to 33.4 s, median 5.3 s |

The path changed more between the two halves than RACK did. The difference in
the median is within that noise, and the slowest copies were all with RACK on:
33.4, 11.4 and 10.4 s. Copies from client to server depend on the client's stack,
and ranged from 2.8 to 14.2 s either way. No run had a reconnect.

## What changed in the helper

- `CreateNetTUN` sets `tcpip.TCPRecovery(0)`: no RACK and no tail loss probes.
  tailscale made the same change for a report with the same signature
  ([lessons from other stacks](userspace-stacks.md#7-loss-recovery)). The
  watchdog alone keeps a session through RACK's slow recovery, but the transfer
  still waits up to about 25 s, and through Datum Connect RACK bought no speed
  that showed above the path's noise.
- The helper no longer sets gVisor's `TCPUserTimeoutOption`. Each accepted
  connection has a watchdog that reads the endpoint's counters every eighth of
  the user timeout. When the user timeout has passed since the first
  retransmission timeout after the peer was last heard, and the peer has sent
  nothing since, the watchdog resets the connection with an RST. That is what the [configuration guide](../configuration.md#when-a-peer-disappears)
  promises: a busy session ends once the peer stops answering for
  4 × `keepalive_ms`.

## Upgrading gVisor

gVisor from 2026-12-28 (`v0.0.0-20261228185747-75bd1764b004`) builds with two
small changes in `helper/internal/netstack`, passes the helper's tests, and has
both causes. With RACK off, it didn't stall under random loss either. Neither
cause is a reason to upgrade, nor a reason against it.

## Open questions

- Both causes are upstream bugs. Neither has been reported.
- The watchdog counts any segment from the peer as a sign of life. A peer that
  keeps sending while every packet the helper sends is lost would keep a busy
  session open until gVisor's retry limit ends it.
- CUBIC, the other half of tailscale's change, wasn't tried.
- In every configuration on Compute, a few batches in a few hundred failed to
  open their first connection within 10 s, with RACK on or off. That wasn't
  investigated.
- A fix for cause 1 in gVisor would give both fast recovery and RACK's timing.
  The helper builds only with public modules, so it waits for upstream.
