"""Wake a browser deployment's stopped host for a client, and say where it has got to (#2256).

One route, a POST to the function's URL. It reads the host's state from EC2 and answers at once,
never waiting for the host:

  200 {"state": "running"}    connect to the edge
  202 {"state": "starting"}   the host was stopped and was asked to start, or is starting already
  202 {"state": "stopping"}   EC2 refuses a start until the stop has ended (measured 2026-12-19)

with the edge's address beside the state where the module was given one. A 202 carries Retry-After.

RUNNING IS EC2'S WORD, NEVER A PROMISE THE EDGE ANSWERS: the host may be booting, or billet may be about
to stop it. A client whose connection to the edge fails asks here again, after a 200 too.

WHO MAY CALL is decided before EC2 is asked anything. Under AWS_IAM, Lambda has already refused
everyone else and names the caller; with a waker token, the token's SHA-256 is one this function was
given. NEVER AN APPLICATION'S KEY: those are the stopped host's ledger's to judge.

EVERY POST IS ONE LINE IN THE LOG: who called (the IAM principal, or the first eight characters of the
token's SHA-256, never the token), what state it was answered, and whether it started the host, so a
leaked token keeping a development host awake shows. A call that ended in an error is logged too, its
state "error" and whether it started the host null: a start whose answer was lost may have been taken.

WHAT IT CANNOT TELL IT RAISES: a state read that failed, or a start refused for any reason but the two
below, is an error on the function's own metric and a 502 to the caller, never an answer that reads
as a state.
"""

import contextlib
import hashlib
import hmac
import json
import os
import re
import signal

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

INSTANCE_ENV = "BILLET_INSTANCE_ID"
EDGE_ENV = "BILLET_EDGE_URL"
# THE TOKENS' HASHES, comma-separated lower-case hex; empty means the URL's auth is AWS_IAM.
TOKENS_ENV = "BILLET_WAKER_TOKEN_SHA256S"

RETRY_SECONDS = 2
CAPACITY_RETRY_SECONDS = 30

# THE ONE SHAPE `billet init waker-token` MAKES, 32 random bytes in unpadded base64url, so the hash of a
# word somebody chose is never a token: the last character carries four bits, so it is one of sixteen.
_BEARER = re.compile(r"\A(?ai:Bearer) ([A-Za-z0-9_-]{42}[AEIMQUYcgkosw048])\Z")

# EVERYTHING ASKED OF EC2 ENDS BY THIS, by the clock, inside the function's own timeout (waker.tf): an
# invocation Lambda kills logs nothing, and it may have started the host.
WAKE_SECONDS = 25

# EACH CALL IS SENT ONCE: a start sent again would be told the host was already starting, by itself.
_ec2 = boto3.client("ec2", config=Config(connect_timeout=2, read_timeout=6, retries={"total_max_attempts": 1}))


def handler(event, _context):
    context = event.get("requestContext") or {}
    if (context.get("http") or {}).get("method") != "POST":
        # A GET a browser, a crawler or a link preview makes starts nothing.
        return _answer(405, {"error": "method_not_allowed"}, {"Allow": "POST"})

    caller = _caller(event, context)
    if caller is None:
        _log("unrecognized", None, False)
        return _answer(401, {"error": "unauthenticated"}, {"WWW-Authenticate": "Bearer"})

    try:
        with _within(WAKE_SECONDS):
            state, started = _wake(os.environ[INSTANCE_ENV])
    except Exception:
        _log(caller, "error", None)
        raise
    _log(caller, state, started)

    if state == "gone":
        return _answer(410, {"error": "gone", "state": state})
    if state == "no_capacity":
        return _answer(503, {"error": state, "state": "stopped"}, {"Retry-After": str(CAPACITY_RETRY_SECONDS)})

    body = {"state": state}
    if os.environ.get(EDGE_ENV):
        body["edge"] = os.environ[EDGE_ENV]
    if state == "running":
        return _answer(200, body)
    return _answer(202, body, {"Retry-After": str(RETRY_SECONDS)})


@contextlib.contextmanager
def _within(seconds):
    """Raise TimeoutError in what it wraps once the seconds have passed.

    A name's lookup is the C library's, which ends by its own bound before this can interrupt it.
    """

    def expired(_signal, _frame):
        raise TimeoutError("EC2 did not answer in time")

    before = signal.signal(signal.SIGALRM, expired)
    signal.setitimer(signal.ITIMER_REAL, seconds)
    try:
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, before)


def _caller(event, context):
    """Who called, or None for nobody this function serves."""
    hashes = [h for h in os.environ.get(TOKENS_ENV, "").split(",") if h]
    if not hashes:
        # AWS_IAM: Lambda authorised the caller before this ran. A call naming no principal did not
        # come through the URL, and is refused.
        arn = ((context.get("authorizer") or {}).get("iam") or {}).get("userArn")
        return arn if isinstance(arn, str) and arn else None

    header = (event.get("headers") or {}).get("authorization", "")
    match = _BEARER.match(header)
    if match is None:
        return None

    digest = hashlib.sha256(match.group(1).encode()).hexdigest()
    # EVERY HASH IS COMPARED, in constant time, so nothing of which one matched is in the timing.
    known = [hmac.compare_digest(digest, h) for h in hashes]
    return f"token {digest[:8]}" if any(known) else None


def _wake(instance_id):
    """The host's state, and whether this call started it."""
    state = _state(instance_id)
    if state != "stopped":
        return state, False

    try:
        answer = _ec2.start_instances(InstanceIds=[instance_id])
    except ClientError as err:
        code = err.response.get("Error", {}).get("Code")
        if code == "IncorrectInstanceState":
            # IT MOVED SINCE IT WAS READ, or its stop has not quite ended: the caller asks again.
            state = _state(instance_id)
            return ("stopping" if state == "stopped" else state), False
        if code == "InsufficientInstanceCapacity":
            return "no_capacity", False
        raise

    changes = [c for c in answer.get("StartingInstances", []) if c.get("InstanceId") == instance_id]
    if len(changes) != 1:
        raise RuntimeError("EC2 did not say it started the host")
    before, now = ((changes[0].get(k) or {}).get("Name") for k in ("PreviousState", "CurrentState"))
    # THE STATES A START IS ACCEPTED FROM, and the two it leaves: any other says nothing of who started it.
    if before not in ("stopped", "pending", "running") or now not in ("pending", "running"):
        raise RuntimeError("EC2 did not say what state the start left the host in")
    # ANOTHER CALL'S START, or the scheduled wake's, answers this one too: it started nothing.
    return ("running" if now == "running" else "starting"), before == "stopped"


def _state(instance_id):
    """EC2's word for the host's state, in this function's."""
    answer = _ec2.describe_instances(InstanceIds=[instance_id])
    found = [i for r in answer["Reservations"] for i in r["Instances"] if i["InstanceId"] == instance_id]
    if len(found) != 1:
        raise RuntimeError("EC2 did not describe the host")

    name = found[0]["State"]["Name"]
    if name in ("running", "stopping", "stopped"):
        return name
    if name == "pending":
        return "starting"
    if name in ("shutting-down", "terminated"):
        return "gone"
    raise RuntimeError("EC2 named a state this function does not know")


def _log(caller, state, started):
    print(json.dumps({"event": "wake", "caller": caller, "state": state, "started_host": started}))


def _answer(status, body, headers=None):
    return {
        "statusCode": status,
        "headers": {"Content-Type": "application/json", "Cache-Control": "no-store", **(headers or {})},
        "body": json.dumps(body),
    }
