#!/usr/bin/python3
"""Minimal PID 1 for the test container: reap every orphan, never exit.

Podman's --init (catatonit) is not guaranteed to exist here, and zombie
assertions are meaningless if PID 1 does not reap reparented orphans.
"""
import os
import time

while True:
    try:
        os.wait()
    except ChildProcessError:
        time.sleep(0.05)
