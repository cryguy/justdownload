"""Reads the cache and local dir TestParityFixture wrote with huggingface_hub
itself, offline, and compares hfcache's files with the ones hf writes.

Usage: python -I parity.py <work dir>   (run through parity.sh)
"""

import hashlib
import json
import os
import sys
import tempfile
from pathlib import Path

work = Path(sys.argv[1])
m = json.loads((work / "manifest.json").read_text())
os.environ["HF_HUB_OFFLINE"] = "1"
os.environ["HF_HUB_CACHE"] = m["cache"]
os.environ["HF_HUB_DISABLE_SYMLINKS_WARNING"] = "1"

import huggingface_hub  # noqa: E402
from huggingface_hub import file_download as fd  # noqa: E402
from huggingface_hub import _local_folder as lf  # noqa: E402
from huggingface_hub import hf_hub_download, scan_cache_dir, try_to_load_from_cache  # noqa: E402

failures = []


def check(name, ok, detail=""):
    print(("ok   " if ok else "FAIL ") + name + (f"  ({detail})" if detail and not ok else ""))
    if not ok:
        failures.append(name)


print(f"huggingface_hub {huggingface_hub.__version__}, symlinks disabled in fixture: {m['symlinks_disabled']}")
repo, commit = m["repo_id"], m["commit"]

# The cache: hf resolves main through our ref and returns our pointer.
for f in m["files"]:
    for rev in ("main", commit):
        p = hf_hub_download(repo, f["Path"], revision=rev)
        check(f"cache  hf_hub_download({f['Path']!r}, revision={rev[:7]}) is our pointer", p == f["Pointer"], f"{p} != {f['Pointer']}")
    data = Path(f["Pointer"]).read_bytes()
    check(f"cache  {f['Path']} content reads through the pointer", data == f["Content"].encode())
    real = hashlib.sha256(data).hexdigest() if len(f["Etag"]) == 64 else hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()
    check(f"cache  {f['Path']} etag is the real hash of its bytes", real == f["Etag"], f"{real} != {f['Etag']}")
    want_lock = os.path.join(m["cache"], ".locks", fd.repo_folder_name(repo_id=repo, repo_type="model"), f"{f['Etag']}.lock")
    check(f"cache  lock path for {f['Path']} is hf's", want_lock == f["Lock"], f"{want_lock} != {f['Lock']}")
    if not m["symlinks_disabled"]:
        link = os.readlink(f["Pointer"])
        want = os.path.relpath(f["Blob"], os.path.dirname(f["Pointer"]))
        check(f"cache  {f['Path']} links to {link!r}, as os.path.relpath gives", link == want, f"{link!r} != {want!r}")

check("cache  missing.txt is cached as missing", try_to_load_from_cache(repo, "missing.txt") is fd._CACHED_NO_EXIST)

info = scan_cache_dir(m["cache"])
check("scan   no warnings", not info.warnings, str(info.warnings))
repos = [r for r in info.repos if r.repo_id == repo]
check("scan   lists the repo", len(repos) == 1, str(info.repos))
if repos:
    r = repos[0]
    revs = list(r.revisions)
    check("scan   one revision at our commit, ref main", len(revs) == 1 and revs[0].commit_hash == commit and set(revs[0].refs) == {"main"}, str(revs))
    check("scan   both files", revs and sorted(str(f.file_name) for f in revs[0].files) == ["c.json", "config.json"], str(revs and revs[0].files))
    print(f"       size_on_disk={r.size_on_disk} nb_files={r.nb_files} refs={sorted(r.refs)}")
print(f"       incomplete_files={[str(x.file_path) for x in getattr(info, 'incomplete_files', [])]}")

# The local dir: hf takes our metadata and returns our file without the Hub.
local = m["local_dir"]
for f in m["files"]:
    meta = lf.read_download_metadata(Path(local), f["Path"])
    check(f"local  hf reads our metadata for {f['Path']}", meta is not None and meta.commit_hash == commit and meta.etag == f["Etag"], str(meta))
    p = hf_hub_download(repo, f["Path"], local_dir=local, revision=commit)
    check(f"local  hf_hub_download({f['Path']!r}, local_dir, revision=commit) is our file", os.path.abspath(p) == os.path.abspath(f["LocalFile"]), f"{p} != {f['LocalFile']}")
    paths = lf.get_local_download_paths(Path(local), f["Path"])
    for name, ours, hfs in [
        ("file", f["LocalFile"], paths.file_path),
        ("metadata", f["LocalMeta"], paths.metadata_path),
        ("lock", f["LocalLock"], paths.lock_path),
        ("incomplete", f["LocalIncomplete"], paths.incomplete_path(f["Etag"])),
    ]:
        check(f"local  {name} path for {f['Path']} is hf's", str(ours) == str(hfs), f"{ours} != {hfs}")
    check(f"local  our partial is not hf's incomplete name", not f["LocalPartial"].endswith(".incomplete"))

# Bytes: hf's own writers on a twin folder give the same files.
with tempfile.TemporaryDirectory() as twin:
    twin = Path(twin)
    lf._create_cachedir_tag(twin)
    check("bytes  CACHEDIR.TAG", (twin / "CACHEDIR.TAG").read_bytes() == (Path(m["cache"]) / "CACHEDIR.TAG").read_bytes())
    fd._cache_commit_hash_for_specific_revision(str(twin), "main", commit)
    ours_ref = Path(m["cache"]) / m["folder"] / "refs" / "main"
    check("bytes  refs/main", (twin / "refs" / "main").read_bytes() == ours_ref.read_bytes())
    lf.write_download_metadata(twin, "x", commit, "e")
    hf_meta = (twin / ".cache" / "huggingface" / "download" / "x.metadata").read_bytes().split(b"\n")
    our_meta = Path(m["files"][0]["LocalMeta"]).read_bytes().split(b"\n")
    check("bytes  metadata line shape (3 lines, same line ending)", len(hf_meta) == len(our_meta) and hf_meta[0].endswith(b"\r") == our_meta[0].endswith(b"\r"), f"{hf_meta} vs {our_meta}")
    hfdir = Path(local) / ".cache" / "huggingface"
    check("bytes  local .gitignore", (twin / ".cache" / "huggingface" / ".gitignore").read_bytes() == (hfdir / ".gitignore").read_bytes())
    check("bytes  local CACHEDIR.TAG", (twin / ".cache" / "huggingface" / "CACHEDIR.TAG").read_bytes() == (hfdir / "CACHEDIR.TAG").read_bytes())

print("PARITY OK" if not failures else f"PARITY FAILED: {failures}")
sys.exit(1 if failures else 0)
