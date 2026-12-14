#!/usr/bin/env python3
"""Hold the `sealing_holders` filter (#1599) to every controller's rollout status as
billet writes it, by the collection's dotted name: a key values wait on is lost only
when every controller answered and proves it absent, and could-not-tell is never lost.
"""

import importlib
import json
import os
import pathlib
import sys
import tempfile

sys.dont_write_bytecode = True

CHECKOUT = pathlib.Path(__file__).resolve().parents[4]

UNKNOWN = {"unknown": "permission denied"}


def report(*keys, sealing=None):
    """One controller's registered result, its sealing keys as (id, fingerprint, waited_on)."""
    if sealing is None:
        sealing = {"keys": [dict(id=i, fingerprint=fp, waited_on=w, recorded="fp-" + i) for i, fp, w in keys]}
    return dict(rc=0, stdout=json.dumps({"schema": 1, "sealing": sealing}))


def results(**by_host):
    return [dict(item=host, **result) for host, result in by_host.items()]


C = ["control-a", "control-b"]

ROWS = [
    ("one holds it, one lacks it",
     results(**{"control-a": report(("k1", "fp-k1", True)), "control-b": report(("k1", None, True))}),
     C, dict(lost=[], held=["k1"])),
    ("neither holds it: lost",
     results(**{"control-a": report(("k1", None, True)), "control-b": report(("k1", None, True))}),
     C, dict(lost=["k1"], held=[])),
    ("another key under its id is not holding it",
     results(**{"control-a": report(("k1", "other", True)), "control-b": report(("k1", None, True))}),
     C, dict(lost=["k1"], held=[])),
    ("a key nothing waits on is never lost",
     results(**{"control-a": report(("k1", None, False)), "control-b": report(("k1", None, False))}),
     C, dict(lost=[], held=[], untold=0)),
    ("one could not read its file: untold, not lost",
     results(**{"control-a": report(("k1", UNKNOWN, True)), "control-b": report(("k1", None, True))}),
     C, dict(lost=[], held=[], untold=1)),
    ("one unreachable: untold, not lost",
     results(**{"control-a": report(("k1", None, True)), "control-b": dict(unreachable=True)}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("one without a prepared answerer in this converge: untold",
     results(**{"control-a": report(("k1", None, True)), "control-b": dict(skipped=True)}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("one whose billet says nothing of keys: untold",
     results(**{"control-a": report(("k1", None, True)), "control-b": dict(rc=0, stdout='{"schema": 1}')}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("one from a billet before #1599, with no waited_on: untold",
     results(**{"control-a": report(("k1", None, True)),
                "control-b": dict(rc=0, stdout=json.dumps({"sealing": {"keys": [{"id": "k1", "fingerprint": None}]}}))}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("one whose sealing is unknown: untold",
     results(**{"control-a": report(("k1", None, True)), "control-b": report(sealing=UNKNOWN)}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("one whose rollout status failed: untold",
     results(**{"control-a": report(("k1", None, True)), "control-b": dict(rc=1, stdout="")}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("a key with no fingerprint member: untold, not absent",
     results(**{"control-a": report(("k1", None, True)),
                "control-b": dict(rc=0, stdout=json.dumps({"sealing": {"keys": [{"id": "k1", "waited_on": True, "recorded": "fp-k1"}]}}))}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("a key one report does not name: untold",
     results(**{"control-a": report(("k1", None, True)), "control-b": report()}),
     C, dict(lost=[], held=[], untold=1)),
    ("a controller no result names: untold",
     results(**{"control-a": report(("k1", None, True))}),
     C, dict(lost=[], held=[], untold=1, silent=1)),
    ("each held where it is, and one lost beside them",
     results(**{"control-a": report(("k1", "fp-k1", True), ("k2", None, True), ("k3", None, True)),
                "control-b": report(("k1", None, True), ("k2", "fp-k2", True), ("k3", None, True))}),
     C, dict(lost=["k3"], held=["k1", "k2"])),
]


def main():
    sys.path.insert(0, str(CHECKOUT))
    with tempfile.TemporaryDirectory() as elsewhere:
        cwd = os.getcwd()
        os.chdir(elsewhere)
        try:
            mod = importlib.import_module("ansible_collections.billet_dev.billet.plugins.filter.sealing_holders")
        finally:
            os.chdir(cwd)
    where = pathlib.Path(mod.__file__).resolve()
    if CHECKOUT not in where.parents:
        raise SystemExit("sealing_holders_check: imported %s from outside the checkout %s" % (where, CHECKOUT))
    judged = mod.FilterModule().filters()["sealing_holders"]
    for name, regs, controllers, want in ROWS:
        got = judged(regs, controllers)
        for member in ("lost", "held"):
            if got[member] != want[member]:
                raise SystemExit("sealing_holders_check: %s: %s is %r, want %r" % (name, member, got[member], want[member]))
        for member in ("untold", "silent"):
            if len(got[member]) != want.get(member, 0):
                raise SystemExit("sealing_holders_check: %s: %s is %r, want %d" % (name, member, got[member], want.get(member, 0)))
    print("ok   sealing_holders: %d rows" % len(ROWS))


if __name__ == "__main__":
    main()
