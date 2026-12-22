#!/usr/bin/env python3
"""Judge one host's rendered SSM connection for reach aws-ssm (#2359).

Reads the debug module's msg for one host on stdin: a JSON string holding a JSON document
of the connection's variables. Prints `ok` or `bad <what>` on one line, naming the
variable at fault and never its value, since a value may carry something an operator
would not want in a log. `ok` is followed by the instance and its region, which
end-ssm-sessions.py looks for this run's sessions on. The rules are what the amazon.aws.aws_ssm connection needs to
reach a host through converge-aws-ssm's transfer bucket: the connection itself, an
instance or managed-node id, a region, the bucket with its KMS encryption, which the
bucket's policy requires of every object put, and the plugin install-aws-ssm.sh verified,
whose absolute path is the one argument.
"""

import json
import re
import sys

INSTANCE = re.compile(r"(i|mi)-[0-9a-f]{8,17}")
REGION = re.compile(r"[a-z]{2}(-gov|-iso[a-z]?)?-[a-z]+-[0-9]")
BUCKET = re.compile(r"[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]")


def judge(doc, plugin):
    if not isinstance(doc, dict):
        return "bad the render"
    if doc.get("connection") != "amazon.aws.aws_ssm":
        return "bad ansible_connection"
    if not isinstance(doc.get("instance"), str) or not INSTANCE.fullmatch(doc["instance"]):
        return "bad ansible_aws_ssm_instance_id"
    if not isinstance(doc.get("region"), str) or not REGION.fullmatch(doc["region"]):
        return "bad ansible_aws_ssm_region"
    if not isinstance(doc.get("bucket"), str) or not BUCKET.fullmatch(doc["bucket"]):
        return "bad ansible_aws_ssm_bucket_name"
    if doc.get("sse") != "aws:kms":
        return "bad ansible_aws_ssm_bucket_sse_mode"
    if not isinstance(doc.get("kms"), str) or not doc["kms"]:
        return "bad ansible_aws_ssm_bucket_sse_kms_key_id"
    # THE VERIFIED PLUGIN, exactly: the connection runs whatever this names, and with it
    # unset, /usr/local/bin/session-manager-plugin, which nothing verified.
    if doc.get("plugin") != plugin:
        return "bad ansible_aws_ssm_plugin"
    return f"ok {doc['instance']} {doc['region']}"


def main():
    if len(sys.argv) != 2 or not sys.argv[1].startswith("/"):
        print("bad the verified plugin's path")
        return
    try:
        outer = json.loads(sys.stdin.read())
        doc = json.loads(outer["msg"])
    except (ValueError, KeyError, TypeError):
        print("bad the render")
        return
    print(judge(doc, sys.argv[1]))


if __name__ == "__main__":
    main()
