"""Writes an owner's home as a coding agent does, and says what a cut took of it (#1158).

write NAME           append a line five times a second in three ways until stopped, each
                     line's outcome recorded on the guest's own disk
want NAME            read what NAME's workspace writes, and record how long that waited
stop                 end the writer
judge NAME AT LASTS KEPT  what the home holds of what NAME's writer was told was saved, as JSON,
                     for a cut that began at AT and lasted LASTS, a line saved KEPT before
                     it counted as saved before; times in seconds from AT
"""
import json
import os
import signal
import sys
import threading
import time

HOME = "/var/lib/billet/home/claude/cut-"
WAYS = ("reopened", "held", "synced")


def write(way, path, record):
    held, n = None, 0
    while True:
        n += 1
        began = time.time()
        try:
            f = held if held is not None else os.open(path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
            if way == "held":
                held = f
            try:
                line = b"%s %d\n" % (way.encode(), n)
                if os.write(f, line) != len(line):
                    raise OSError(0, "a short write")
                if way == "synced":
                    os.fsync(f)
            finally:
                if way != "held":
                    os.close(f)
            said = "ok"
        except OSError as e:
            said = "errno=%d" % e.errno
            if held is not None:
                try:
                    os.close(held)
                except OSError:
                    pass
                held = None
        record.write("%d %.3f %.3f %s\n" % (n, began, time.time(), said))
        record.flush()
        time.sleep(0.2)


def judge(where, at, lasts, kept):
    said = {}
    for way in WAYS:
        with open("%s/homecut.%s.record" % (where, way)) as f:
            rows = [r.split() for r in f]
        with open("%s/%s" % (where, way)) as f:
            # WITH ITS NEWLINE, so a last line cut short is not read as whole.
            there = list(f)
        held = set(there)
        saved = [r for r in rows if r[3] == "ok"]
        # BY WHEN ITS SAVE ANSWERED: until then nothing told the writer it was saved.
        gone = [r for r in saved if "%s %s\n" % (way, r[0]) not in held]
        lost = [float(r[2]) - at for r in gone]
        said[way] = {
            "saved": len(saved),
            "saved_before": sum(1 for r in saved if float(r[2]) - at < -kept),
            "failed": len(rows) - len(saved),
            "missing": len(lost),
            "earliest_missing": round(min(lost), 3) if lost else None,
            "latest_missing": round(max(lost), 3) if lost else None,
            "longest": round(max((float(r[2]) - float(r[1]) for r in rows), default=0), 1),
            # BEGUN AFTER THE CUT ENDED, AND IN THE HOME: the writer goes on.
            "saved_after": sum(
                1 for r in saved if float(r[1]) - at > lasts and "%s %s\n" % (way, r[0]) in held
            ),
            "duplicate": len(there) - len(held),
            # WHICH THEY WERE, [line, begun, answered]: a line under way through the cut, or the
            # next one, which the times above cannot tell apart.
            "missing_lines": [
                [int(r[0]), round(float(r[1]) - at, 3), round(float(r[2]) - at, 3)] for r in gone[:3]
            ],
        }
    print(json.dumps(said))


def main():
    what = sys.argv[1]
    if what == "write":
        os.makedirs(HOME + sys.argv[2], mode=0o700, exist_ok=True)
        with open("/tmp/homecut.pid", "w") as f:
            f.write(str(os.getpid()))
        for way in WAYS:
            record = open("/tmp/homecut.%s.record" % way, "w")
            path = HOME + sys.argv[2] + "/" + way
            threading.Thread(target=write, args=(way, path, record), daemon=True).start()
        signal.pause()
    elif what == "want":
        with open("/tmp/homecut.wanting", "w") as f:
            f.write("%f" % time.time())
        for way in WAYS:
            began = time.time()
            with open(HOME + sys.argv[2] + "/" + way) as f:
                n = len(f.readlines())
            with open("/tmp/homecut.wanted", "a") as f:
                f.write("%s: %d lines after %.1f s; " % (way, n, time.time() - began))
    elif what == "stop":
        with open("/tmp/homecut.pid") as f:
            pid = int(f.read())
        os.kill(pid, signal.SIGTERM)
        for _ in range(100):
            if not os.path.exists("/proc/%d" % pid):
                return
            time.sleep(0.1)
        sys.exit("the writer never ended")
    elif what == "judge":
        judge(HOME + sys.argv[2], float(sys.argv[3]), float(sys.argv[4]), float(sys.argv[5]))


main()
