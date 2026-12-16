"""Checks that Python's filelock (hf's lock) and hfcache.Lock exclude each
other on one lock file, both ways. The Go side is the hfcache test binary
run as a helper process (TestHelperProcess).

Usage: python lock_interop.py <hfcache test binary> <lock file path>
   (run through lock_interop.sh)
"""

import os
import subprocess
import sys

from filelock import FileLock, Timeout

binary, path = sys.argv[1], sys.argv[2]
failures = []


def check(name, ok, detail=""):
    print(("ok   " if ok else "FAIL ") + name + (f"  ({detail})" if detail and not ok else ""), flush=True)
    if not ok:
        failures.append(name)


def hf_lock(p):
    # What hf's WeakFileLock builds.
    try:
        return FileLock(p, mode=0o664, fallback_to_soft=False)
    except TypeError:
        return FileLock(p, mode=0o664)


def helper(mode):
    env = dict(os.environ, HFCACHE_LOCK_HELPER=mode, HFCACHE_LOCK_PATH=path)
    return subprocess.Popen(
        [binary, "-test.run=^TestHelperProcess$"], env=env, text=True,
        stdin=subprocess.PIPE, stdout=subprocess.PIPE,
    )


def expect(proc, want):
    got = proc.stdout.readline().strip()
    check(f"go {want}", got == want, f"said {got!r}")


print(f"lock file: {path}")

# Python holds it: Go sees it busy, waits, and gets it once Python lets go.
lock = hf_lock(path)
lock.acquire()
print("py   acquired", flush=True)
probe = helper("probe")
expect(probe, "busy")
probe.wait()
waiter = helper("wait")
expect(waiter, "waiting")
lock.release()
print("py   released", flush=True)
expect(waiter, "acquired")

# Go holds it: Python's acquire(timeout=1) times out, then succeeds after.
try:
    hf_lock(path).acquire(timeout=1)
    check("py   acquire(timeout=1) times out while Go holds it", False, "acquired")
except Timeout:
    check("py   acquire(timeout=1) times out while Go holds it", True)
try:
    from huggingface_hub.utils import WeakFileLock

    try:
        with WeakFileLock(path, timeout=1):
            check("py   hf's WeakFileLock(timeout=1) times out while Go holds it", False, "acquired")
    except Timeout:
        check("py   hf's WeakFileLock(timeout=1) times out while Go holds it", True)
except ImportError:
    print("     (huggingface_hub not installed: WeakFileLock not checked)")
waiter.stdin.write("release\n")
waiter.stdin.flush()
expect(waiter, "released")
waiter.wait()
lock = hf_lock(path)
try:
    lock.acquire(timeout=5)
    check("py   acquires after Go released", True)
    lock.release()
except Timeout:
    check("py   acquires after Go released", False, "timed out")
print(f"lock file after release exists: {os.path.exists(path)}")

print("INTEROP OK" if not failures else f"INTEROP FAILED: {failures}")
sys.exit(1 if failures else 0)
