#!/usr/bin/env python3
# Copyright (c) 2026 junioryono
# Apache-2.0

"""The scripted systemd-run and billet the cordon's task files are driven against (#1673).

Invoked as `node-cordon-fake.py ROLE CASE_DIR ARG...`, ROLE being `systemd-run` or `billet`.
Every call is appended to CASE_DIR/calls.jsonl as its role and argv. systemd-run takes its
options (each `-p` with its value), records them, and runs the rest as a command, as systemd's
does with --pipe --wait. billet answers from CASE_DIR/case.json: `inspect` for `release
inspect`, `drain` for `drain`, `resume` for `resume`, each {"rc": N, "stdout": TEXT,
"stderr": TEXT}, the last two optional; a
question the case does not answer is exit 97, which no case expects.
"""

import json
import os
import subprocess
import sys

sys.dont_write_bytecode = True


def main():
    role, case_dir, args = sys.argv[1], sys.argv[2], sys.argv[3:]
    with open(os.path.join(case_dir, "calls.jsonl"), "a", encoding="utf-8") as log:
        log.write(json.dumps({"role": role, "argv": args}) + "\n")

    if role == "systemd-run":
        i = 0
        while i < len(args) and args[i].startswith("-"):
            i += 2 if args[i] == "-p" else 1
        sys.exit(subprocess.run(args[i:], check=False).returncode)

    with open(os.path.join(case_dir, "case.json"), encoding="utf-8") as f:
        case = json.load(f)

    question = "inspect" if args[:2] == ["release", "inspect"] else args[0] if args else ""
    answer = case.get(question)
    if answer is None:
        sys.exit(97)

    sys.stdout.write(answer.get("stdout", ""))
    sys.stderr.write(answer.get("stderr", ""))
    sys.exit(answer.get("rc", 0))


if __name__ == "__main__":
    main()
