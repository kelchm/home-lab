#!/usr/bin/env python3
"""Get files out of Hangar under their real names, without running Hangar.

Needs git, psql, a PostgreSQL holding a restored copy of Hangar's database
(standard PG* variables), and the folder of its bucket:
/volume1/object-storage/data/k8s-prod-hangar on Athena, or a copy of it.
Reads both, changes neither. docs/runbooks/hangar.md has the procedure.

    recover.py BUCKET_FOLDER OUTPUT_FOLDER [PATTERN ...]

A pattern selects repositories, such as 'datasets/birdsong/*'. Without one,
everything is written. Exits 1 if any file is missing or damaged.
"""
import csv
import fnmatch
import hashlib
import io
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

HEADS = """
SELECT r.id, r.type || 's/' || n.name || '/' || r.name AS name, f.target
FROM repos r
JOIN namespaces n ON n.id = r.namespace_id
JOIN refs f ON f.repo_id = r.id AND f.name = CASE
  WHEN r.default_branch LIKE 'refs/%' THEN r.default_branch
  ELSE 'refs/heads/' || r.default_branch END
WHERE r.deleted_at IS NULL
ORDER BY 2
"""
# A large file's entry in Git: its real content is stored once, by SHA-256.
POINTER = re.compile(
    rb"\Aversion https://git-lfs\.github\.com/spec/v1\n(?:[a-z0-9.-]+ .*\n)*?"
    rb"oid sha256:([0-9a-f]{64})\nsize (\d+)\n"
)


def copy_checked(source, target, digest, size):
    """Copy a stored file and say what is wrong with it, if anything."""
    if not source.exists():
        return "not in the bucket"
    seen, count = hashlib.sha256(), 0
    with open(source, "rb") as src, open(target, "wb") as dst:
        while chunk := src.read(1 << 20):
            seen.update(chunk)
            count += len(chunk)
            dst.write(chunk)
    if count == size and seen.hexdigest() == digest:
        return None
    target.unlink()
    return "DAMAGED in the bucket"


def recover(repo_id, commit, bucket, out):
    """Write one repository's newest version. Returns (files written, problems)."""
    written, problems = 0, []
    with tempfile.TemporaryDirectory() as scratch:
        git = ["git", f"--git-dir={scratch}"]
        subprocess.run([*git, "init", "-q", "--bare"], check=True)
        # The bucket holds ordinary git packs; borrow them where they are.
        Path(scratch, "objects/info/alternates").write_text(f"{bucket}/git/{repo_id}\n")
        listing = subprocess.run(
            [*git, "ls-tree", "-r", "-z", "--full-tree", commit], check=True, capture_output=True
        ).stdout
        for row in listing.split(b"\0")[:-1]:
            meta, raw_path = row.split(b"\t", 1)
            mode, kind, oid = meta.decode().split()
            path = os.fsdecode(raw_path)
            if kind != "blob" or mode == "120000":
                problems.append((path, f"skipped, not a plain file ({kind} {mode})"))
                continue
            data = subprocess.run([*git, "cat-file", "blob", oid], check=True, capture_output=True).stdout
            target = out / path
            target.parent.mkdir(parents=True, exist_ok=True)
            if pointer := POINTER.match(data):
                digest = pointer[1].decode()
                stored = bucket / "lfs/sha256" / digest[:2] / digest[2:4] / digest
                if problem := copy_checked(stored, target, digest, int(pointer[2])):
                    problems.append((path, problem))
                    continue
            else:
                target.write_bytes(data)
            written += 1
    return written, problems


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    bucket, out, patterns = Path(sys.argv[1]).resolve(), Path(sys.argv[2]), sys.argv[3:] or ["*"]
    rows = subprocess.run(
        ["psql", "-X", "--csv", "-v", "ON_ERROR_STOP=1", "-c", HEADS], check=True, capture_output=True, text=True
    ).stdout
    failed = matched = 0
    for repo in csv.DictReader(io.StringIO(rows)):
        if not any(fnmatch.fnmatch(repo["name"], p) for p in patterns):
            continue
        matched += 1
        target = out / repo["name"]
        if target.exists():
            sys.exit(f"{target} already exists; choose an empty output folder")
        try:
            written, problems = recover(repo["id"], repo["target"], bucket, target)
        except (OSError, subprocess.CalledProcessError) as error:
            written, problems = 0, [("", f"FAILED: {error}")]
        failed += bool(problems)
        print(f"{repo['name']}: {written} files" + (f", {len(problems)} problems" if problems else ""), flush=True)
        for path, problem in problems:
            print(f"  {path}: {problem}")
    print(f"{matched} repositories, {failed} with problems")
    return 1 if failed or not matched else 0


if __name__ == "__main__":
    sys.exit(main())
