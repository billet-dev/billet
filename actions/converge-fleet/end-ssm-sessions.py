#!/usr/bin/env python3
"""End what this run left open on its hosts under reach aws-ssm (#2417).

A session whose client was killed is still active minutes later (measured 2026-12-22), so
a cancelled converge leaves its sessions on the host unless something ends them.

A SESSION IS THIS RUN'S BY ITS NAME ALONE. Systems Manager names a session
<role session name>-<suffix>, and converge-aws-ssm's role may end any session opened by the
same role under the same role session name, another job's included. So one is ended only
where that name holds this run's id and attempt, and only on a host this run rendered.
Under any other name nothing is ended, and what is still open is counted and said.

NOTHING HERE FAILS THE JOB: the converge has been judged, and a session left open closes
at Session Manager's idle timeout. What could not be told is said as that.

The one argument is the file of hosts converge.sh wrote, an instance and its region a line.
"""

import os
import re
import sys

import boto3
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError

# AWS answers no slower than this, and a job's last steps are not held up for longer.
QUICK = Config(connect_timeout=10, read_timeout=20, retries={"max_attempts": 3, "mode": "standard"})


def is_this_runs(name, run, attempt):
    """Whether a role session name holds this run's id and attempt, as <run>-<attempt>."""
    if not re.fullmatch(r"[0-9]+", run) or not re.fullmatch(r"[0-9]+", attempt):
        return False
    return re.search(rf"(?<![0-9]){run}-{attempt}(?![0-9])", name) is not None


def opened_by(name, session):
    """Whether a session id is one opened under this role session name, and no longer one."""
    return re.fullmatch(re.escape(name) + r"-[0-9A-Za-z]+", session) is not None


def why(err):
    """An AWS refusal by its code, or a failure by its kind: never its message, which names the account."""
    if isinstance(err, ClientError):
        return err.response.get("Error", {}).get("Code", "ClientError")
    return type(err).__name__


def main():
    targets = {}
    with open(sys.argv[1], encoding="utf-8") as f:
        for line in f:
            instance, region = line.split()
            targets.setdefault(region, set()).add(instance)
    if not targets:
        return
    try:
        region = sorted(targets)[0]
        caller = boto3.client("sts", region_name=region, config=QUICK).get_caller_identity()
    except (BotoCoreError, ClientError) as err:
        print(f"::warning::whether this run left an SSM session open could not be told: AWS did not say who is asking ({why(err)})")
        return
    # <role id>:<role session name>; an IAM user has no session name, and its id is all there is.
    _, _, name = caller["UserId"].partition(":")

    left, untold = [], []
    for region, instances in sorted(targets.items()):
        ssm = boto3.client("ssm", region_name=region, config=QUICK)
        for instance in sorted(instances):
            try:
                pages = ssm.get_paginator("describe_sessions").paginate(
                    State="Active", Filters=[{"key": "Target", "value": instance}])
                left += [(ssm, s["SessionId"]) for page in pages for s in page["Sessions"]
                         if name and opened_by(name, s["SessionId"])]
            except (BotoCoreError, ClientError) as err:
                untold.append(f"{instance} ({why(err)})")
    if untold:
        print(f"::warning::whether this run left an SSM session open could not be told on {', '.join(untold)}")

    if not is_this_runs(name, os.environ.get("GITHUB_RUN_ID", ""), os.environ.get("GITHUB_RUN_ATTEMPT", "")):
        print(f"::warning::this action ends no SSM session, because the role session name does not hold this run's id and "
              f"attempt, so another job's sessions may be under it too. {len(left)} under it are active on this run's hosts. Give "
              "configure-aws-credentials a role-session-name ending in ${{ github.run_id }}-${{ github.run_attempt }}.")
        return

    ended, refused = 0, []
    for ssm, session in left:
        try:
            ssm.terminate_session(SessionId=session)
            ended += 1
        except (BotoCoreError, ClientError) as err:
            refused.append(why(err))
    if ended:
        print(f"ended {ended} SSM sessions this run had left open")
    if refused:
        print(f"::warning::{len(refused)} SSM sessions this run opened are still active and could not be ended "
              f"({', '.join(sorted(set(refused)))}); each closes at Session Manager's idle timeout. AccessDeniedException "
              "means the role is from a converge-aws-ssm older than this action: apply the module at this release.")


if __name__ == "__main__":
    main()
