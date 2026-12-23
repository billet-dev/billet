"""Unit tests for the waker (#2256).

boto3 and botocore are the AWS Lambda runtime's, not installed in CI, so they are stubbed before the
handler is imported.
Run: python3 -m unittest terraform/modules/browser-deployment/lambda/waker_test.py
"""

import contextlib
import hashlib
import io
import json
import os
import re
import sys
import time
import types
import unittest
from unittest import mock


class _ClientError(Exception):
    def __init__(self, code):
        super().__init__(code)
        self.response = {"Error": {"Code": code}}


_ec2 = mock.MagicMock()

_boto3 = types.ModuleType("boto3")
_clients = []
_boto3.client = lambda name, config: _clients.append(config) or {"ec2": _ec2}[name]
sys.modules["boto3"] = _boto3

_botocore = types.ModuleType("botocore")
_botocore_exceptions = types.ModuleType("botocore.exceptions")
_botocore_exceptions.ClientError = _ClientError
_botocore.exceptions = _botocore_exceptions
_botocore_config = types.ModuleType("botocore.config")
_botocore_config.Config = lambda **given: given
_botocore.config = _botocore_config
sys.modules["botocore"] = _botocore
sys.modules["botocore.exceptions"] = _botocore_exceptions
sys.modules["botocore.config"] = _botocore_config

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import waker  # noqa: E402

HOST = "i-0123456789abcdef0"
# The shape `billet init waker-token` writes: 43 characters of base64url.
TOKEN = "q8Zr1n0wP2vXk9fJt3LmYb7cHs5dGa4eUi6oTzRx-QE"
OTHER = "Lw3_Vb8sNc1kQy6tHj0pRf5gZx2mDa9uEo7iKqTnBvA"
ARN = "arn:aws:sts::123456789012:assumed-role/ci/session"


def _digest(token):
    return hashlib.sha256(token.encode()).hexdigest()


def _described(*names, instance=HOST):
    return [{"Reservations": [{"Instances": [{"InstanceId": instance, "State": {"Name": n}}]}]} for n in names]


def _started(previous="stopped", current="pending"):
    return {"StartingInstances": [{"InstanceId": HOST, "PreviousState": {"Name": previous}, "CurrentState": {"Name": current}}]}


def _event(method="POST", token=None, arn=ARN):
    event = {"headers": {}, "requestContext": {"http": {"method": method}}}
    if arn:
        event["requestContext"]["authorizer"] = {"iam": {"userArn": arn}}
    if token:
        event["headers"]["authorization"] = f"Bearer {token}"
    return event


class WakerTest(unittest.TestCase):
    def setUp(self):
        _ec2.reset_mock(return_value=True, side_effect=True)

    def call(self, event, tokens="", edge=""):
        env = {waker.INSTANCE_ENV: HOST, waker.TOKENS_ENV: tokens, waker.EDGE_ENV: edge}
        out = io.StringIO()
        with mock.patch.dict(os.environ, env), contextlib.redirect_stdout(out):
            try:
                answer = waker.handler(event, None)
            finally:
                self.output = out.getvalue()
                self.logged = [json.loads(line) for line in self.output.splitlines()]
        return answer["statusCode"], json.loads(answer["body"]), answer["headers"]

    def test_a_stopped_host_is_started_and_the_call_says_so(self):
        _ec2.describe_instances.side_effect = _described("stopped")
        _ec2.start_instances.return_value = _started()
        status, body, headers = self.call(_event(), edge="https://browsers.example.com")
        self.assertEqual((status, body), (202, {"state": "starting", "edge": "https://browsers.example.com"}))
        self.assertEqual(headers["Retry-After"], "2")
        _ec2.start_instances.assert_called_once_with(InstanceIds=[HOST])
        self.assertEqual(self.logged, [{"event": "wake", "caller": ARN, "state": "starting", "started_host": True}])

    def test_a_start_another_call_made_is_not_this_ones(self):
        _ec2.describe_instances.side_effect = _described("stopped")
        _ec2.start_instances.return_value = _started("pending")
        self.assertEqual(self.call(_event())[0], 202)
        self.assertFalse(self.logged[0]["started_host"])

    def test_a_host_found_running_by_its_start_is_said_running(self):
        _ec2.describe_instances.side_effect = _described("stopped")
        _ec2.start_instances.return_value = _started("running", "running")
        self.assertEqual(self.call(_event())[:2], (200, {"state": "running"}))
        self.assertFalse(self.logged[0]["started_host"])

    def test_every_other_state_is_answered_and_starts_nothing(self):
        for name, want in {
            "running": (200, {"state": "running"}),
            "pending": (202, {"state": "starting"}),
            "stopping": (202, {"state": "stopping"}),
            "terminated": (410, {"error": "gone", "state": "gone"}),
            "shutting-down": (410, {"error": "gone", "state": "gone"}),
        }.items():
            with self.subTest(name):
                _ec2.describe_instances.side_effect = _described(name)
                status, body, headers = self.call(_event())
                self.assertEqual((status, body), want)
                self.assertEqual("Retry-After" in headers, status == 202)
                self.assertEqual(len(self.logged), 1)
                self.assertFalse(self.logged[0]["started_host"])
        _ec2.start_instances.assert_not_called()

    def test_a_start_ec2_refuses_since_the_state_moved_is_its_state_read_again(self):
        for after, want in {"stopping": "stopping", "pending": "starting", "running": "running",
                            "stopped": "stopping"}.items():
            with self.subTest(after):
                _ec2.describe_instances.side_effect = _described("stopped", after)
                _ec2.start_instances.side_effect = _ClientError("IncorrectInstanceState")
                self.assertEqual(self.call(_event())[1], {"state": want})
                self.assertFalse(self.logged[0]["started_host"])

    def test_no_capacity_is_said_as_itself(self):
        _ec2.describe_instances.side_effect = _described("stopped")
        _ec2.start_instances.side_effect = _ClientError("InsufficientInstanceCapacity")
        status, body, headers = self.call(_event())
        self.assertEqual((status, body), (503, {"error": "no_capacity", "state": "stopped"}))
        self.assertEqual(headers["Retry-After"], "30")
        self.assertFalse(self.logged[0]["started_host"])

    def test_what_it_cannot_tell_is_raised(self):
        cases = {
            "a start refused for another reason": (_described("stopped"), _ClientError("UnauthorizedOperation"), _ClientError),
            "a read that failed": (_ClientError("RequestLimitExceeded"), None, _ClientError),
            "a state not known": (_described("sleeping"), None, RuntimeError),
            "another host described": (_described("running", instance="i-other"), None, RuntimeError),
            "no host described": ([{"Reservations": []}], None, RuntimeError),
            "a start that names nothing": (_described("stopped"), None, RuntimeError),
            "another started": (_described("stopped"), None, RuntimeError),
            "a start with no states": (_described("stopped"), None, RuntimeError),
            "a start with no state before": (_described("stopped"), None, RuntimeError),
            "a start that left it stopped": (_described("stopped"), None, RuntimeError),
            "a start from a state not known": (_described("stopped"), None, RuntimeError),
        }
        for name, (described, refused, want) in cases.items():
            with self.subTest(name):
                started = {
                    "another started": [{**_started()["StartingInstances"][0], "InstanceId": "i-other"}],
                    "a start with no states": [{"InstanceId": HOST}],
                    "a start from a state not known": _started("sleeping")["StartingInstances"],
                    "a start with no state before": [{"InstanceId": HOST, "CurrentState": {"Name": "pending"}}],
                    "a start that left it stopped": [{**_started()["StartingInstances"][0], "CurrentState": {"Name": "stopped"}}],
                }.get(name, [])
                _ec2.describe_instances.side_effect = described
                _ec2.start_instances.side_effect = refused
                _ec2.start_instances.return_value = {"StartingInstances": started}
                with self.assertRaises(want):
                    self.call(_event())
                # WHO CALLED IS KEPT, and that whether it started the host is not known.
                self.assertEqual(self.logged, [{"event": "wake", "caller": ARN, "state": "error", "started_host": None}])

    def test_a_start_never_answered_is_logged_as_not_known(self):
        _ec2.describe_instances.side_effect = _described("stopped")
        _ec2.start_instances.side_effect = lambda **_: time.sleep(10)
        with mock.patch.object(waker, "WAKE_SECONDS", 0.05), self.assertRaises(TimeoutError):
            self.call(_event())
        self.assertEqual(self.logged, [{"event": "wake", "caller": ARN, "state": "error", "started_host": None}])

    def test_it_ends_inside_the_functions_timeout_and_sends_no_call_twice(self):
        (config,) = _clients
        self.assertEqual(config["retries"], {"total_max_attempts": 1})
        with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "waker.tf")) as f:
            timeout = int(re.search(r"^  timeout\s*= (\d+)$", f.read(), re.M).group(1))
        self.assertGreater(waker.WAKE_SECONDS, 0)
        self.assertLessEqual(waker.WAKE_SECONDS + 5, timeout)

    def test_only_a_post_wakes(self):
        for method in ("GET", "HEAD", "OPTIONS", None):
            with self.subTest(method):
                status, _, headers = self.call(_event(method=method))
                self.assertEqual((status, headers["Allow"]), (405, "POST"))
        _ec2.describe_instances.assert_not_called()

    def test_a_token_is_known_by_its_hash_and_logged_by_its_start(self):
        for token in (TOKEN, OTHER):
            with self.subTest(token):
                _ec2.describe_instances.side_effect = _described("running")
                # No principal: a URL with no IAM auth names none.
                status, _, _ = self.call(_event(token=token, arn=None), tokens=f"{_digest(OTHER)},{_digest(TOKEN)}")
                self.assertEqual(status, 200)
                self.assertEqual(self.logged[0]["caller"], f"token {_digest(token)[:8]}")
                self.assertNotIn(token, self.output)

    def test_the_schemes_case_is_the_clients(self):
        for scheme in ("bearer", "BEARER", "bEaReR"):
            with self.subTest(scheme):
                _ec2.describe_instances.side_effect = _described("running")
                event = _event(arn=None)
                event["headers"]["authorization"] = f"{scheme} {TOKEN}"
                self.assertEqual(self.call(event, tokens=_digest(TOKEN))[0], 200)

    def test_an_unknown_caller_reaches_nothing(self):
        cases = {
            "another token": (_event(token="A" * 43), _digest(TOKEN)),
            "no token": (_event(arn=None), _digest(TOKEN)),
            # A principal is no credential where the URL asks for a token.
            "a principal where a token is asked": (_event(), _digest(TOKEN)),
            "a word somebody chose": (_event(token="correct-horse-battery-staple"), _digest("correct-horse-battery-staple")),
            "a token and more": (_event(token=TOKEN + "A"), _digest(TOKEN + "A")),
            "a shape 32 bytes never have": (_event(token=TOKEN[:-1] + "F"), _digest(TOKEN[:-1] + "F")),
            "a letter outside ASCII": (_event(token="\u017f" + TOKEN[1:]), _digest("\u017f" + TOKEN[1:])),
            "a token in another alphabet": (_event(token="+" * 43), _digest("+" * 43)),
            "no principal under AWS_IAM": (_event(token=TOKEN, arn=None), ""),
        }
        for name, (event, tokens) in cases.items():
            with self.subTest(name):
                status, body, _ = self.call(event, tokens=tokens)
                self.assertEqual((status, body), (401, {"error": "unauthenticated"}))
                self.assertEqual(self.logged[0]["caller"], "unrecognized")
        _ec2.describe_instances.assert_not_called()


if __name__ == "__main__":
    unittest.main()
