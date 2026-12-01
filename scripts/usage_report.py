#!/usr/bin/env python3
"""Token-usage report for ARTEX's claude-cli backend.

Reads the Claude Code session logs that the claude-cli provider leaves under
~/.claude/projects (one .jsonl per Claude Code session, in project directories
whose names contain "artex-claude-sessions") and prints where the tokens go:
cache writes at session start vs later, cache reads, output, invented
post-tool-call text, and sessions by length.

Stateless calls (--no-session-persistence) leave no log; use the llm_usage
ledger (GET /api/tokens/breakdown, call_mode=stateless) for those.

Usage:
  python scripts/usage_report.py [--days 7] [--projects ~/.claude/projects] [--json out.json]

Weighted cost uses API list-price ratios relative to uncached input
(1h cache write 2x, cache read 0.1x, output 5x). A subscription is not billed
per token; the weights only rank the buckets against each other.
"""
import argparse
import json
import os
import re
import statistics
import sys
import time
from collections import Counter

W_WRITE, W_READ, W_OUT, W_IN = 2.0, 0.1, 5.0, 1.0
# A tool fence followed by text the model invented in the user's role.
INVENTED = re.compile(r"```tool.*?```.*?(<<<UNTRUSTED_OUTPUT|\n\s*user\s*\n|<total_tokens>)", re.S)


def session_files(projects, since):
    for d in os.listdir(projects):
        if "artex-claude-sessions" not in d:
            continue
        full = os.path.join(projects, d)
        if not os.path.isdir(full):
            continue
        for f in os.listdir(full):
            p = os.path.join(full, f)
            if f.endswith(".jsonl") and os.path.getmtime(p) >= since:
                yield p


def read_calls(path):
    """Return the session's API calls in order, deduped by message id."""
    calls, order = {}, []
    with open(path, encoding="utf-8", errors="replace") as fh:
        for line in fh:
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            msg = ev.get("message") or {}
            if ev.get("type") != "assistant" or msg.get("model") == "<synthetic>":
                continue
            mid, usage = msg.get("id"), msg.get("usage")
            if not mid or not usage:
                continue
            if mid not in calls:
                order.append(mid)
                calls[mid] = {"usage": usage, "text": ""}
            calls[mid]["usage"] = usage  # the last streamed copy is complete
            for blk in msg.get("content") or []:
                if isinstance(blk, dict) and blk.get("type") == "text":
                    calls[mid]["text"] += blk.get("text", "")
    return [calls[m] for m in order]


def u(call, k):
    return int(call["usage"].get(k) or 0)


def pct(n, d):
    return f"{100.0 * n / d:5.1f}%" if d else "  n/a"


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--days", type=float, default=7)
    ap.add_argument("--projects", default=os.path.expanduser("~/.claude/projects"))
    ap.add_argument("--json", help="also write the summary as JSON to this path")
    a = ap.parse_args()
    if not os.path.isdir(a.projects):
        sys.exit(f"no Claude Code projects dir at {a.projects}")

    since = time.time() - a.days * 86400
    sessions = [c for c in (read_calls(p) for p in session_files(a.projects, since)) if c]
    calls = [c for s in sessions for c in s]
    if not calls:
        sys.exit("no claude-cli sessions found in that window")

    tot = {k: sum(u(c, k) for c in calls) for k in
           ("input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens", "output_tokens")}
    first_write = sum(u(s[0], "cache_creation_input_tokens") for s in sessions)
    later_write = tot["cache_creation_input_tokens"] - first_write
    first_calls = [s[0] for s in sessions]
    first_miss = sum(1 for c in first_calls if u(c, "cache_read_input_tokens") < 1000)
    ctx = [u(c, "input_tokens") + u(c, "cache_read_input_tokens") + u(c, "cache_creation_input_tokens") for c in calls]
    invented = [c for c in calls if INVENTED.search(c["text"])]
    runaway = [c for c in calls if u(c, "output_tokens") >= 32000]

    weighted = {
        "cache writes at session start": first_write * W_WRITE,
        "cache writes later in sessions": later_write * W_WRITE,
        "cache reads": tot["cache_read_input_tokens"] * W_READ,
        "output (incl. thinking)": tot["output_tokens"] * W_OUT,
        "uncached input": tot["input_tokens"] * W_IN,
    }
    wsum = sum(weighted.values())

    lengths = Counter()
    for s in sessions:
        n = len(s)
        lengths["1" if n == 1 else "2-5" if n <= 5 else "6-20" if n <= 20 else "20+"] += 1

    print(f"claude-cli usage, last {a.days:g} days: {len(sessions)} sessions, {len(calls)} calls")
    print()
    print(f"  cache writes      {tot['cache_creation_input_tokens']:>14,}   (session start {first_write:,}, later {later_write:,})")
    print(f"  cache reads       {tot['cache_read_input_tokens']:>14,}")
    print(f"  output            {tot['output_tokens']:>14,}")
    print(f"  uncached input    {tot['input_tokens']:>14,}")
    read_ratio = tot["cache_read_input_tokens"] / max(1, sum(tot[k] for k in
                 ("input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens")))
    print(f"  cache-read ratio  {read_ratio:14.3f}")
    print()
    print("Weighted cost share (write 2x, read 0.1x, output 5x):")
    for k, v in sorted(weighted.items(), key=lambda kv: -kv[1]):
        print(f"  {pct(v, wsum)}  {k}")
    print()
    print(f"Context per call: median {statistics.median(ctx):,.0f}, p90 {sorted(ctx)[int(len(ctx) * .9)]:,}, max {max(ctx):,} tokens")
    fw = sorted(u(c, "cache_creation_input_tokens") for c in first_calls)
    print(f"Session-start write: median {statistics.median(fw):,.0f}, p90 {fw[int(len(fw) * .9)]:,} tokens; "
          f"{first_miss}/{len(first_calls)} first calls read <1K from cache")
    print(f"Invented text after a tool call: {len(invented)} calls ({pct(len(invented), len(calls)).strip()}), "
          f"{sum(u(c, 'output_tokens') for c in invented):,} output tokens")
    print(f"Runaway replies (>=32K output): {len(runaway)} calls, {sum(u(c, 'output_tokens') for c in runaway):,} tokens")
    print("Sessions by number of calls: " + ", ".join(f"{k}: {lengths[k]}" for k in ("1", "2-5", "6-20", "20+")))

    if a.json:
        with open(a.json, "w", encoding="utf-8") as fh:
            json.dump({
                "days": a.days, "sessions": len(sessions), "calls": len(calls), "totals": tot,
                "session_start_write": first_write, "later_write": later_write,
                "weighted_share": {k: v / wsum for k, v in weighted.items()},
                "context_median": statistics.median(ctx), "session_start_write_median": statistics.median(fw),
                "first_call_misses": first_miss, "invented_calls": len(invented), "runaway_calls": len(runaway),
                "sessions_by_length": dict(lengths),
            }, fh, indent=2)


if __name__ == "__main__":
    main()
