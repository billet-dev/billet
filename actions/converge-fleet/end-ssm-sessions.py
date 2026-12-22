#!/usr/bin/env python3
"""End what this run left open on its hosts under reach aws-ssm (#2417).

A session whose client was killed is still active minutes later (measured 2026-12-22), so
a cancelled converge leaves its sessions on the host unless something ends them.

A SESSION IS THIS RUN'S BY ITS NAME ALONE. Systems Manager names a session
<role session name>-<suffix>, and converge-aws-ssm's role may end any session opened by the
same role under the same role session name, another job's included. So one is ended only
where that name ends in this run's id and attempt, and only on a host this run rendered.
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
    """Whether a role session name ends in this run's id and attempt, as <run>-<attempt>.

    IN ITS END ALONE: a name that held two runs' pairs would be each one's, and to Systems
    Manager both are one caller.
    """
    if not re.fullmatch(r"[0-9]+", run) or not re.fullmatch(r"[0-9]+", attempt):
        return False
    return re.fullmatch(rf"(.*[^0-9])?{run}-{attempt}", name) is not None


def opened_by(name, session):
    """Whether a session id is one opened under this role session name, and no longer one."""
    return re.fullmatch(re.escape(name) + r"-[0-9A-Za-z]+", session) is not None


def why(err):
    """An AWS refusal by its code, or a failure by its kind: never its message, which names the account."""
    code = err.response.get("Error", {}).get("Code") if isinstance(err, ClientError) else type(err).__name__
    return code if isinstance(code, str) and re.fullmatch(r"[0-9A-Za-z.]{1,64}", code) else "an answer without a code"


def is_refusal(err):
    """Whether AWS answered that it did not do it: a 4xx. A 5xx, or no answer, may have been done."""
    if not isinstance(err, ClientError):
        return False
    status = err.response.get("ResponseMetadata", {}).get("HTTPStatusCode")
    return isinstance(status, int) and 400 <= status < 500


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
    # <role id>:<role session name>. An IAM user has no session name, so none is known by it.
    _, _, name = caller["UserId"].partition(":")
    if not name:
        print("::warning::this action ends no SSM session, and cannot tell whether this run left one open: "
              "the caller is not an assumed role, so its sessions carry no role session name")
        return

    left, untold = [], []
    for region, instances in sorted(targets.items()):
        for instance in sorted(instances):
            try:
                ssm = boto3.client("ssm", region_name=region, config=QUICK)
                for page in ssm.get_paginator("describe_sessions").paginate(
                        State="Active", Filters=[{"key": "Target", "value": instance}]):
                    # KEPT PAGE BY PAGE: a later page that fails takes none of them back.
                    left += [(ssm, s["SessionId"]) for s in page["Sessions"] if opened_by(name, s["SessionId"])]
            except Exception as err:  # one host's answer costs no other host's sessions their end
                untold.append(f"{instance} ({why(err)})")
    if untold:
        print(f"::warning::whether this run left an SSM session open could not be told on {', '.join(untold)}")

    if not is_this_runs(name, os.environ.get("GITHUB_RUN_ID", ""), os.environ.get("GITHUB_RUN_ATTEMPT", "")):
        count = f"{'At least ' if untold else ''}{len(left)} under it"
        print(f"::warning::this action ends no SSM session, because the role session name does not end in this run's id and "
              f"attempt, so another job's sessions may be under it too. {count} are active on this run's hosts. Give "
              "configure-aws-credentials a role-session-name ending in ${{ github.run_id }}-${{ github.run_attempt }}.")
        return

    ended, refused, lost = 0, [], []
    for ssm, session in left:
        try:
            ssm.terminate_session(SessionId=session)
            ended += 1
        except Exception as err:  # nor one session's another's
            (refused if is_refusal(err) else lost).append(why(err))
    if ended:
        print(f"ended {ended} SSM sessions this run had left open")
    if refused:
        print(f"::warning::AWS refused to end {len(refused)} SSM sessions this run opened ({', '.join(sorted(set(refused)))}); "
              "each closes at Session Manager's idle timeout. AccessDeniedException can mean the role is from a "
              "converge-aws-ssm older than this action: apply the module at this release.")
    if lost:
        print(f"::warning::whether {len(lost)} SSM sessions this run opened were ended could not be told: "
              f"AWS gave no sure answer ({', '.join(sorted(set(lost)))})")


if __name__ == "__main__":
    try:
        main()
    except Exception as err:  # its kind alone: a message may carry what AWS answered
        print(f"::warning::whether this run left an SSM session open could not be told: the check failed ({type(err).__name__})")
