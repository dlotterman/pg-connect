#!/usr/bin/env python3
"""Fail when the places that carry pg-connect's version disagree.

pg-connect has one version number. The extension (pg_connect.control), the
compiled module (pg_connect_version() in src/pg_connect.c), the helper
(pg-connect-helper --version), the install script sql/pg_connect--<v>.sql and
CHANGELOG.md must all agree, and the operator guides (README.md, docs/*.md) must
not name another version. The launch word (pgc-supervised-v2) and the
status format (PGCS0001) are versioned separately and are not checked here.
"""
import pathlib
import re
import sys

root = pathlib.Path(__file__).resolve().parents[2]


def find(path, pattern):
    m = re.search(pattern, (root / path).read_text(), re.M)
    if not m:
        sys.exit(f"check_versions: no version found in {path} (pattern {pattern!r})")
    return m.group(1)


control = find("pg_connect.control", r"^default_version\s*=\s*'([^']+)'")
found = {
    "pg_connect.control": control,
    "src/pg_connect.c": find("src/pg_connect.c", r'^#define PG_CONNECT_VERSION "([^"]+)"'),
    "helper/cmd/pg-connect-helper/version.go": find("helper/cmd/pg-connect-helper/version.go", r'^const version = "([^"]+)"'),
}
problems = [f"{p} says {v}, pg_connect.control says {control}" for p, v in found.items() if v != control]

if not (root / f"sql/pg_connect--{control}.sql").is_file():
    problems.append(f"sql/pg_connect--{control}.sql is missing")
if f"sql/pg_connect--{control}.sql" not in (root / "Makefile").read_text():
    problems.append(f"Makefile DATA does not install sql/pg_connect--{control}.sql")

changelog = (root / "CHANGELOG.md").read_text()
if not re.search(rf"^## \[{re.escape(control)}\]", changelog, re.M) and not re.search(r"^## \[Unreleased\]", changelog, re.M):
    problems.append(f"CHANGELOG.md has neither a [{control}] nor an [Unreleased] section")

# Operator guides must not name another version. An upgrade names no target, so that
# it always reaches the version installed.
# The release build runs this in a copy without the guides; it checks what is there.
guides = [root / "README.md", *sorted((root / "docs").glob("*.md"))]
for doc in (str(p.relative_to(root)) for p in guides if p.is_file()):
    for n, line in enumerate((root / doc).read_text().splitlines(), 1):
        if re.search(r"UPDATE\s+TO\s+'", line):
            problems.append(f"{doc}:{n}: use ALTER EXTENSION pg_connect UPDATE without a version")
        for v in re.findall(r"(?:version=|\bv|pg_connect--|pg-connect |-- |`)(\d+\.\d+\.\d+)(?![.\d])", line):
            if v != control:
                problems.append(f"{doc}:{n}: names version {v}, pg_connect.control says {control}")

if problems:
    print("version mismatch:\n  " + "\n  ".join(problems))
    sys.exit(1)
print(f"versions agree: {control}")
