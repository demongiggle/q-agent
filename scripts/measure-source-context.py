#!/usr/bin/env python3
"""Reproduce the six source-context baseline token counts for #108/#109.

Measurement rule (from #108):
  Read each named source file and companion test file in full, count each
  file independently with tiktoken==0.9.0, get_encoding("o200k_base").
  encode_ordinary(text), and sum the lengths.

Usage:
  pip install "tiktoken==0.9.0"
  python3 scripts/measure-source-context.py
  python3 scripts/measure-source-context.py --expanded
  python3 scripts/measure-source-context.py --check
"""
from __future__ import annotations

import argparse
import pathlib
import sys

BASELINE_PAIRS: list[tuple[str, str, int]] = [
    ("internal/state/schedule.go", "internal/state/schedule_test.go", 18515),
    ("internal/runtime/digest.go", "internal/runtime/memory_issue34_test.go", 11904),
    ("internal/config/config.go", "internal/config/mcp_test.go", 14160),
    ("internal/chatgptoauth/oauth.go", "internal/chatgptoauth/oauth_refresh_test.go", 14015),
    ("internal/console/console.go", "internal/console/console_test.go", 15456),
    ("internal/runtime/runtime.go", "internal/runtime/runtime_test.go", 9035),
]

# Complete manifests needed for a correct answer on the base revision.
# Starting pairs alone omit ledger/tombstone, retry, cross-file validation,
# login/callback, menu, and attachment/pre-admission branches.
EXPANDED_MANIFESTS: dict[str, list[str]] = {
    "schedule": [
        "internal/state/schedule.go",
        "internal/state/schedule_test.go",
        "internal/state/schedule_issue64_test.go",
        "internal/runtime/schedule.go",
        "internal/runtime/schedule_issue64_test.go",
        "internal/runtime/schedule_test.go",
    ],
    "digest": [
        "internal/runtime/digest.go",
        "internal/runtime/memory_issue34_test.go",
        "internal/runtime/digest_test.go",
        "internal/runtime/memory_pipeline_test.go",
        "internal/runtime/learning_recall_test.go",
        "internal/state/memory.go",
        "internal/state/memory_test.go",
    ],
    "config": [
        "internal/config/config.go",
        "internal/config/mcp_test.go",
        "internal/config/config_test.go",
        "internal/config/override_test.go",
        "internal/config/migrate_test.go",
        "internal/config/edit_test.go",
        "config.example.toml",
    ],
    "oauth": [
        "internal/chatgptoauth/oauth.go",
        "internal/chatgptoauth/oauth_refresh_test.go",
        "internal/chatgptoauth/oauth_test.go",
        "internal/chatgptoauth/loopback.go",
        "internal/llm/chatgpt.go",
    ],
    "console": [
        "internal/console/console.go",
        "internal/console/console_test.go",
        "internal/console/check_test.go",
        "internal/console/override_test.go",
        "internal/console/login_test.go",
        "docs/console.md",
    ],
    "routing": [
        "internal/runtime/runtime.go",
        "internal/runtime/runtime_test.go",
        "internal/runtime/reply_test.go",
        "internal/runtime/files_test.go",
        "internal/runtime/queue_test.go",
        "internal/runtime/steer_test.go",
        "internal/runtime/shell_extend_test.go",
        "internal/platform/message.go",
    ],
}


def count_file(enc, path: pathlib.Path) -> int:
    return len(enc.encode_ordinary(path.read_text(encoding="utf-8")))


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--expanded", action="store_true", help="also print expanded manifests")
    ap.add_argument("--check", action="store_true", help="fail if baseline totals differ")
    args = ap.parse_args()

    try:
        import tiktoken
    except ImportError:
        print('missing dependency: pip install "tiktoken==0.9.0"', file=sys.stderr)
        return 2
    print(f"tiktoken={tiktoken.__version__} encoding=o200k_base")
    if args.check and tiktoken.__version__ != "0.9.0":
        print(
            f"expected tiktoken==0.9.0 for --check, got {tiktoken.__version__}",
            file=sys.stderr,
        )
        return 1
    enc = tiktoken.get_encoding("o200k_base")
    ok = True
    for src, test, want in BASELINE_PAIRS:
        a = count_file(enc, pathlib.Path(src))
        b = count_file(enc, pathlib.Path(test))
        total = a + b
        mark = "OK" if total == want else "MISMATCH"
        if total != want:
            ok = False
        print(f"{src} {a} + {test} {b} = {total} (frozen {want}) [{mark}]")
    if args.expanded:
        print("\n# expanded manifests (complete answer on base revision)")
        for name, files in EXPANDED_MANIFESTS.items():
            total = 0
            print(f"## {name}")
            for f in files:
                n = count_file(enc, pathlib.Path(f))
                total += n
                print(f"  {f}: {n}")
            print(f"  TOTAL: {total}")
    if args.check and not ok:
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
