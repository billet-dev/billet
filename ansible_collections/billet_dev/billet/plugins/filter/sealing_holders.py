#!/usr/bin/python
# Copyright (c) 2026 junioryono
# Apache-2.0

"""The `sealing_holders` filter (#1599): from every controller's `billet rollout status
--json`, as the host role's loop registered it, which sealing keys values wait on no
controller holds.

Each report's `sealing.keys` names every key the ledger registers as a file, with the
fingerprint of the file that controller holds under its id (a string, null for none, or
`{"unknown": why}`), whether values wait on it, and the fingerprint the ledger recorded.
A controller holds a key when its file's fingerprint is the recorded one; it proves the
key absent when its fingerprint is null or another. A key is LOST only when every
controller answered and every one proves it absent; it is UNTOLD when none holds it and
any controller could not say (a report not read, not parsed, from a billet that says
nothing of keys, an unknown sealing member or fingerprint, a key its report does not
name). Could-not-tell is never "nobody holds it".
"""

from __future__ import absolute_import, division, print_function

import json

__metaclass__ = type


def _report(result):
    """A controller's report as its keys by id, or the reason it says nothing."""
    if not isinstance(result, dict):
        return None, "no result was registered"
    if result.get("skipped"):
        return None, "it has no prepared answerer in this converge"
    if result.get("unreachable"):
        return None, "it could not be reached"
    if result.get("rc") != 0:
        return None, "its rollout status exited %s" % result.get("rc")
    try:
        doc = json.loads(result.get("stdout") or "")
    except ValueError:
        return None, "its rollout status was not JSON"
    sealing = doc.get("sealing") if isinstance(doc, dict) else None
    if not isinstance(sealing, dict):
        return None, "its billet says nothing of sealing keys"
    if "unknown" in sealing:
        return None, "it could not say: %s" % sealing["unknown"]
    keys = sealing.get("keys")
    if not isinstance(keys, list):
        return None, "its report carries no list of keys"
    out = {}
    for k in keys:
        if not isinstance(k, dict) or not isinstance(k.get("id"), str) or not k["id"] or k["id"] in out:
            return None, "its report names a key that has no id, or one twice"
        if not isinstance(k.get("waited_on"), bool) or not isinstance(k.get("recorded"), str):
            return None, "its billet does not say which keys values wait on"
        if "fingerprint" not in k:
            return None, "its report carries no fingerprint for key %s" % k["id"]
        out[k["id"]] = k
    return out, None


def sealing_holders(results, controllers):
    """Judge the registered results of the controllers' rollout status, one per
    controller in `controllers` (a result's `item`). Answers `lost` (key ids values wait
    on that every controller proves it does not hold), `untold` (`id: why` for keys none
    holds and some could not say), `silent` (`controller: why` for each controller that
    said nothing of keys) and `held` (key ids some controller holds)."""
    by_host = {}
    for result in results or []:
        if isinstance(result, dict) and isinstance(result.get("item"), str):
            by_host[result["item"]] = result

    reports, silent = {}, {}
    for host in controllers or []:
        keys, why = _report(by_host.get(host))
        if keys is None:
            silent[host] = why
        else:
            reports[host] = keys

    waited = sorted({key for keys in reports.values() for key, k in keys.items() if k["waited_on"]})

    lost, untold, held = [], [], []
    for key in waited:
        holders, unknown = [], []
        for host, keys in reports.items():
            k = keys.get(key)
            if k is None:
                unknown.append("%s's report does not name it" % host)
                continue
            fp = k.get("fingerprint")
            if isinstance(fp, str) and fp == k["recorded"]:
                holders.append(host)
            elif not (fp is None or isinstance(fp, str)):
                unknown.append("%s could not read its file" % host)
        if holders:
            held.append(key)
        elif unknown or silent or not controllers:
            reasons = unknown + ["%s said nothing: %s" % (host, why) for host, why in sorted(silent.items())]
            untold.append("%s: %s" % (key, "; ".join(reasons) or "no controller is listed"))
        else:
            lost.append(key)

    return {
        "lost": lost,
        "untold": untold,
        "silent": ["%s: %s" % (host, why) for host, why in sorted(silent.items())],
        "held": held,
    }


class FilterModule(object):
    def filters(self):
        return {"sealing_holders": sealing_holders}
