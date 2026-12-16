#!/usr/bin/env python3
"""Check relative links in the repository's Markdown files.

For every tracked or untracked-but-not-ignored *.md file (helper/third_party is
always skipped), each relative link must point at an existing file or
directory, and a #fragment that points into a Markdown file must match one of
its headings (GitHub's anchor rules). Links inside fenced code blocks and
inline code are ignored, as are absolute URLs and mailto: links.

Usage: python3 test/ci/check_links.py   (from anywhere in the repository)
Exit status 1 if any link is broken.
"""
import os
import re
import subprocess
import sys
import urllib.parse

ROOT = subprocess.run(["git", "rev-parse", "--show-toplevel"], capture_output=True,
                      text=True, check=True, cwd=os.path.dirname(os.path.abspath(__file__))).stdout.strip()
SKIP = ("helper/third_party/",)

INLINE = re.compile(r"!?\[(?:[^\[\]]|\[[^\]]*\])*\]\(\s*<?([^)\s>]+)>?(?:\s+\"[^\"]*\")?\s*\)")
REFDEF = re.compile(r"^\s{0,3}\[[^\]]+\]:\s*<?(\S+?)>?(?:\s+.*)?$")
HTMLREF = re.compile(r"""<(?:img|a)\b[^>]*?\b(?:src|href)=["']([^"']+)["']""", re.I)
FENCE = re.compile(r"^\s{0,3}(```+|~~~+)")
HEADING = re.compile(r"^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$")


def md_files():
    out = subprocess.run(["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.md"],
                         capture_output=True, check=True, cwd=ROOT).stdout.decode()
    return sorted(p for p in set(out.split("\0")) if p and not p.startswith(SKIP)
                  and os.path.isfile(os.path.join(ROOT, p)))


def strip_code(lines, inline=True):
    """Yield (lineno, text) outside fenced blocks, with inline code removed if inline."""
    fence = None
    for n, line in enumerate(lines, 1):
        m = FENCE.match(line)
        if m:
            mark = m.group(1)
            if fence is None:
                fence = mark[0] * len(mark)
                continue
            if mark.startswith(fence):
                fence = None
                continue
        if fence is None:
            yield n, re.sub(r"(`+)(?:(?!\1).)+?\1", "", line) if inline else line


def slug(text):
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", text)  # link text only
    text = re.sub(r"<[^>]+>", "", text).replace("`", "").lower()
    text = re.sub(r"[^\w\- ]", "", text, flags=re.UNICODE)
    return text.replace(" ", "-")


_anchors = {}


def anchors(path):
    if path not in _anchors:
        seen, out = {}, set()
        with open(path, encoding="utf-8") as f:
            for _, line in strip_code(f.read().splitlines(), inline=False):
                m = HEADING.match(line)
                if not m:
                    continue
                s = slug(m.group(2))
                k = seen.get(s, 0)
                seen[s] = k + 1
                out.add(s if k == 0 else f"{s}-{k}")
        _anchors[path] = out
    return _anchors[path]


def main():
    files = md_files()
    broken, checked = [], 0
    for rel in files:
        path = os.path.join(ROOT, rel)
        with open(path, encoding="utf-8") as f:
            lines = f.read().splitlines()
        for n, line in strip_code(lines):
            targets = INLINE.findall(line) + HTMLREF.findall(line)
            m = REFDEF.match(line)
            if m:
                targets.append(m.group(1))
            for t in targets:
                if re.match(r"^[a-z][a-z0-9+.-]*:", t, re.I) or t.startswith("//"):
                    continue  # absolute URL, mailto:, etc.
                checked += 1
                target, _, frag = t.partition("#")
                target = urllib.parse.unquote(target)
                dest = path if target == "" else os.path.normpath(os.path.join(os.path.dirname(path), target))
                where = f"{rel}:{n}: {t}"
                if not os.path.exists(dest):
                    broken.append(f"{where}  (no such file)")
                    continue
                if not os.path.realpath(dest).startswith(ROOT + os.sep) and os.path.realpath(dest) != ROOT:
                    broken.append(f"{where}  (outside the repository)")
                    continue
                if frag and dest.endswith(".md") and os.path.isfile(dest):
                    if urllib.parse.unquote(frag).lower() not in anchors(dest):
                        broken.append(f"{where}  (no heading #{frag})")
    for b in broken:
        print("BROKEN  " + b)
    print(f"{len(files)} Markdown files, {checked} relative links checked, {len(broken)} broken")
    return 1 if broken else 0


if __name__ == "__main__":
    sys.exit(main())
