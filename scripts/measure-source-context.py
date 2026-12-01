#!/usr/bin/env python3
"""Reproduce frozen and post-refactor source-context counts for #108.

Measurement rule (from #108):
  Read each named source file and companion test file in full, count each
  file independently with tiktoken==0.9.0, get_encoding("o200k_base").
  encode_ordinary(text), and sum the lengths.

Usage:
  pip install "tiktoken==0.9.0"
  python3 scripts/measure-source-context.py
  python3 scripts/measure-source-context.py --expanded
  python3 scripts/measure-source-context.py --check --root PATH_TO_BASE_CHECKOUT
  python3 scripts/measure-source-context.py --after --expanded --check
"""
from __future__ import annotations

import argparse
import pathlib
import sys

BASELINE_PAIRS = {
    "schedule": ("internal/state/schedule.go", "internal/state/schedule_test.go", 18515),
    "digest": ("internal/runtime/digest.go", "internal/runtime/memory_issue34_test.go", 11904),
    "config": ("internal/config/config.go", "internal/config/mcp_test.go", 14160),
    "oauth": ("internal/chatgptoauth/oauth.go", "internal/chatgptoauth/oauth_refresh_test.go", 14015),
    "console": ("internal/console/console.go", "internal/console/console_test.go", 15456),
    "routing": ("internal/runtime/runtime.go", "internal/runtime/runtime_test.go", 9035),
}

# Extra files needed to answer or verify the specific maintenance question,
# with the frozen total including the starting pair.
TASK_EXTRAS = {
    "digest": (("internal/state/memory.go",), 16591),
    "oauth": (("internal/llm/chatgpt.go", "internal/llm/chatgpt_test.go"), 21453),
    "routing": (("internal/runtime/settings_test.go", "internal/runtime/models_test.go"), 14250),
}


# Full verification manifests after the six refactors, including caller fixtures.
AFTER_TASKS = {
    "schedule": (8883, (
        "internal/state/schedule_recurrence.go",
        "internal/state/schedule.go",
        "internal/state/schedule_test.go",
    )),
    "digest": (7438, (
        "internal/runtime/digest_notes.go",
        "internal/runtime/memory_issue34_test.go",
        "internal/state/memory.go",
    )),
    "config": (7452, (
        "internal/config/config.go",
        "internal/config/mcp.go",
        "internal/config/mcp_test.go",
    )),
    "oauth": (19603, (
        "internal/chatgptoauth/refresh.go",
        "internal/chatgptoauth/refresh_decisions_test.go",
        "internal/chatgptoauth/oauth.go",
        "internal/chatgptoauth/refresh_lock.go",
        "internal/chatgptoauth/files.go",
        "internal/chatgptoauth/oauth_refresh_test.go",
        "internal/llm/chatgpt.go",
        "internal/llm/chatgpt_test.go",
        "internal/llm/openai_test.go",
    )),
    "console": (9921, (
        "internal/console/console.go",
        "internal/console/console_test.go",
        "internal/console/config_actions.go",
        "internal/console/invocation_contract_test.go",
    )),
    "routing": (11289, (
        "internal/runtime/inbound.go",
        "internal/runtime/task_admission.go",
        "internal/runtime/runtime_test.go",
        "internal/runtime/settings_test.go",
        "internal/runtime/models_test.go",
        "internal/runtime/inbound_contract_test.go",
    )),
}


def count_file(enc, path: pathlib.Path) -> int:
    return len(enc.encode_ordinary(path.read_text(encoding="utf-8")))


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", type=pathlib.Path, default=pathlib.Path.cwd(),
                    help="checkout containing the measured files (default: current directory)")
    ap.add_argument("--expanded", action="store_true", help="list all task files and counts")
    ap.add_argument("--check", action="store_true", help="fail if baseline totals differ")
    ap.add_argument("--after", action="store_true",
                    help="measure the refactored full-task manifests against the frozen tasks")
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
    if args.after:
        for name, (expected, files) in AFTER_TASKS.items():
            before = TASK_EXTRAS.get(name, ((), BASELINE_PAIRS[name][2]))[1]
            counts = [(file, count_file(enc, args.root / file)) for file in files]
            total = sum(n for _, n in counts)
            if args.expanded:
                for file, n in counts:
                    print(f"  {file}: {n}")
            print(f"{name}: {before} -> {total} ({(total - before) / before:+.1%})")
            if total != expected:
                print(f"  measured {total}, recorded {expected}")
            ok &= total == expected and total < before
        return int(args.check and not ok)

    for name, (src, test, pair_expected) in BASELINE_PAIRS.items():
        a = count_file(enc, args.root / src)
        b = count_file(enc, args.root / test)
        pair_total = a + b
        pair_ok = pair_total == pair_expected
        mark = "OK" if pair_ok else "MISMATCH"
        print(f"{src} {a} + {test} {b} = {pair_total} (frozen {pair_expected}) [{mark}]")
        ok &= pair_ok

        if args.expanded or args.check:
            extras, task_expected = TASK_EXTRAS.get(name, ((), pair_expected))
            counts = [(file, count_file(enc, args.root / file)) for file in extras]
            task_total = pair_total + sum(n for _, n in counts)
            task_ok = task_total == task_expected
            mark = "OK" if task_ok else "MISMATCH"
            if args.expanded:
                print(f"## {name}")
                for file, n in [(src, a), (test, b), *counts]:
                    print(f"  {file}: {n}")
            print(f"{name} TOTAL: {task_total} (frozen {task_expected}) [{mark}]")
            ok &= task_ok

    if args.check and not ok:
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
