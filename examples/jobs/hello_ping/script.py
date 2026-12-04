# /// script
# requires-python = ">=3.11"
# dependencies = []
# ///
import datetime
import json
import os
import sys


def main() -> None:
    raw = sys.stdin.read().strip()
    payload = json.loads(raw) if raw else {"args": {}, "context": {}}
    args = payload.get("args") or {}
    ctx = payload.get("context") or {}

    greeting = args.get("greeting", "こんにちは")
    trigger = ctx.get("trigger", "manual")
    dry_run = bool(ctx.get("dry_run", False))
    job_id = os.environ.get("JOB_ID", "hello_ping")
    now = datetime.datetime.now().isoformat(timespec="seconds")

    print(f"hello_ping debug: job_id={job_id} trigger={trigger} dry_run={dry_run}", file=sys.stderr)

    result = {
        "notify": True,
        "mode": "direct",
        "priority": "casual",
        "channel": "default",
        "message": f"{greeting}！({job_id} @ {now})",
        "data": {
            "job_id": job_id,
            "trigger": trigger,
            "dry_run": dry_run,
            "timestamp": now,
        },
    }
    print(json.dumps(result, ensure_ascii=False))


if __name__ == "__main__":
    main()
