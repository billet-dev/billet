#!/usr/bin/env python3
"""Fetch the corresponding source of a billet guest image (#584).

    fetch-image-sources.py MANIFEST KERNEL_VERSION KERNEL_CONFIG OUT

MANIFEST is the image's IMAGE_SOURCES.tsv. Every source package a row classified
`gnu` or `unclassified` names is downloaded at its exact version and checked
against the digests its own description gives, together with the Linux tarball
the guest kernel was built from (KERNEL_VERSION, held to scripts/kernel/linux.pin)
and the configuration it was built with (KERNEL_CONFIG), as the source
`guest-kernel`. Each lands in a directory of its own under OUT, which must be new or
empty, and OUT/index.tsv accounts for every source the manifest needs: one row per
file fetched (source, version, `fetched`, the file, its sha256 and size), and one
per source reviewed as under no GNU license (`reviewed`, and `-` for the rest).

WHERE EACH SOURCE IS KEPT, so a version stays downloadable after its archive
moves on (measured 2026-10-21): Ubuntu's archive, through Launchpad, which keeps
every published version; the PPAs the template adds and removes again, through
Launchpad, which keeps only the published one, so the build fetches it now; the
PostgreSQL archive, apt-archive.postgresql.org, which keeps every version; and
Adoptium's own source tarball beside each Temurin release.

A FILE LAUNCHPAD WOULD NOT SERVE IS ASKED OF UBUNTU'S ARCHIVE, AND A SOURCE STILL
UNFETCHED OF BOTH AGAIN. On 2026-12-10 Launchpad's +sourcefiles answered 503s and
timeouts, and then nothing, for about forty minutes (03:30 to 04:10 UTC), past each
file's retries, and both legs of the guest build failed with 5 and 8 sources of
about 440 unfetched. A file of Ubuntu's primary archive that Launchpad does not
answer within its retries is asked of the archive's pool, archive.ubuntu.com,
under each component in turn, and kept only if it is the file the .dsc Launchpad
served names, by its name, its size and its sha256: the same bytes, wherever they
came from. The .dsc itself comes from Launchpad alone, since nothing else vouches
for it. And a source that still could not be fetched for want of an answer is
asked for once more, in a final pass after a wait, each file with longer waits
between its attempts, all within the deadline. A file that answers with other
bytes than the .dsc names, or one Launchpad says is not there, fails at once.

A FILE LAUNCHPAD SERVES TOO SLOWLY TO FINISH IN TIME IS TAKEN FROM THE POOL TOO (#1490).
On 2026-12-04 mysql-8.0's 490 MB orig tarball still had 100 MB to come at about
170 KB/s when the 90-minute deadline failed the x86_64 build, every other source done;
on 2026-12-10 Launchpad sent the build's large files at 120 to 190 KB/s, while from
the same site that day one connection took mysql's tarball at 8.4 MB/s from
Launchpad and 21 MB/s from the pool. A transfer from Launchpad of a file the .dsc
gives a size for is judged once it has run its grace: when what is left of it, at
the rate it has kept so far, would take longer than its budget, it is given up, the
same file is asked of the pool, and only if the pool has it under no component is
it asked of Launchpad again, with no budget, under the deadline as before.

IT ENDS BY A DEADLINE, NAMING WHAT IT WAS STILL FETCHING (#993). An aarch64 run
sat silent for two and a half hours, holding its builder (2026-11-30), where a
whole fetch takes 4 to 45 minutes. Every socket operation is bounded, so a silent
server fails its transfer through the retries; a slow one, or a resolver that
never answers, is ended by the deadline, which prints each transfer in flight
with what it received and when. A line every few minutes says how far it got.

A row classified `unclassified` (no readable copyright file) whose source
scripts/runner-images/reviewed-licenses.tsv names is a package reviewed by hand as
under no GNU license, and is left out. Any other source that cannot be fetched and
verified fails the run, naming each one: a published image without its source is
the thing this exists to prevent.

Environment, for tests only:
  BILLET_SOURCES_DEADLINE    5400 (seconds for the whole fetch)
  BILLET_SOURCES_TIMEOUT     60 (seconds for one socket operation)
  BILLET_SOURCES_PROGRESS    300 (seconds between progress lines)
  BILLET_SOURCES_GRACE       60 (seconds past the deadline before the hard stop)
  BILLET_SOURCES_FINAL_WAIT  300 (seconds before the final pass asks again)
  BILLET_SOURCES_FINAL_DELAY 15 (seconds of the final pass's first wait between attempts)
  BILLET_SOURCES_SLOW_GRACE  120 (seconds a transfer from Launchpad runs before it is judged)
  BILLET_SOURCES_SLOW_BUDGET 600 (seconds the rest of such a transfer may take at its rate)
  BILLET_SOURCES_LAUNCHPAD   https://launchpad.net
  BILLET_SOURCES_ARCHIVE     https://archive.ubuntu.com/ubuntu
  BILLET_SOURCES_PGDG        https://apt-archive.postgresql.org/pub/repos/apt
  BILLET_SOURCES_ADOPTIUM    https://github.com
  BILLET_SOURCES_KERNEL      https://cdn.kernel.org/pub/linux/kernel/v6.x
  BILLET_SOURCES_PIN         scripts/kernel/linux.pin
  BILLET_SOURCES_REVIEWED    scripts/runner-images/reviewed-licenses.tsv
"""

import concurrent.futures
import hashlib
import http.client
import math
import os
import queue
import re
import shutil
import signal
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
LAUNCHPAD = os.environ.get("BILLET_SOURCES_LAUNCHPAD", "https://launchpad.net")
ARCHIVE = os.environ.get("BILLET_SOURCES_ARCHIVE", "https://archive.ubuntu.com/ubuntu")
# THE ARCHIVE'S COMPONENTS, in the order a file of Ubuntu's primary archive is looked for
# in its pool: the .dsc says nothing of which one holds it.
COMPONENTS = ("main", "universe", "restricted", "multiverse")
PGDG = os.environ.get("BILLET_SOURCES_PGDG", "https://apt-archive.postgresql.org/pub/repos/apt")
ADOPTIUM = os.environ.get("BILLET_SOURCES_ADOPTIUM", "https://github.com")
KERNEL = os.environ.get("BILLET_SOURCES_KERNEL", "https://cdn.kernel.org/pub/linux/kernel/v6.x")
PIN = os.environ.get("BILLET_SOURCES_PIN", os.path.join(HERE, "kernel", "linux.pin"))
REVIEWED = os.environ.get("BILLET_SOURCES_REVIEWED", os.path.join(HERE, "runner-images", "reviewed-licenses.tsv"))

# THE PPAS GITHUB'S TEMPLATE ADDS FOR A PACKAGE AND REMOVES AGAIN, by the source
# package they serve: a version with `ppa` in it is fetched from there. The
# template's installers name them (install-git.sh's GIT_REPO); a test holds this
# table to them.
PPAS = {"git": "~git-core/+archive/ubuntu/ppa"}

TEMURIN = re.compile(r"^temurin-([0-9]+)-jdk$")
TEMURIN_VERSION = re.compile(r"^([0-9]+)\.0\.([0-9]+)\.([0-9]+)\.[0-9]+\+([0-9]+)(-[0-9A-Za-z.+~]+)?$")
SAFE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9.+~_-]*$")
ATTEMPTS = 5
# THE FINAL PASS'S PATIENCE: more attempts, each wait longer, beginning at 15 seconds, so a
# file is asked for over about eight minutes where the first pass asks over half of one.
FINAL_ATTEMPTS = 6
# TWICE THE SLOWEST WHOLE FETCH MEASURED (45 minutes, 2026-11-02, run 41388166734).
def seconds(name, default):
    """A duration from the environment, or NaN for one that is not a number, which
    main refuses under its hard stop: a refusal here, at import, would be said with
    no timer armed."""
    try:
        return float(os.environ.get(name, default))
    except ValueError:
        return float("nan")


DEADLINE = seconds("BILLET_SOURCES_DEADLINE", "5400")
TIMEOUT = seconds("BILLET_SOURCES_TIMEOUT", "60")
PROGRESS = seconds("BILLET_SOURCES_PROGRESS", "300")
GRACE = seconds("BILLET_SOURCES_GRACE", "60")
FINAL_WAIT = seconds("BILLET_SOURCES_FINAL_WAIT", "300")
FINAL_DELAY = seconds("BILLET_SOURCES_FINAL_DELAY", "15")
SLOW_GRACE = seconds("BILLET_SOURCES_SLOW_GRACE", "120")
SLOW_BUDGET = seconds("BILLET_SOURCES_SLOW_BUDGET", "600")
# THE HARD STOP'S STATUS, apart from the deadline's 1, so what ended a run is known.
HARD_STOP = 3


class Failure(Exception):
    """A source that could not be fetched or verified."""


class Unreachable(Failure):
    """A file that did not answer whole within its retries: asked of the archive's pool,
    and in the final pass. Never a verdict on its bytes."""


class Slow(Unreachable):
    """A transfer from Launchpad that, at the rate it kept, would not finish within its
    budget: given up at once, never retried there, and asked of the archive's pool."""


class NotThere(Failure):
    """An answer saying the file is not there: 403, 404 or 410. Final where it came
    from."""


class InFlight:
    """The transfers under way, each with what it received and when it last did, so
    a deadline can say what it was waiting for."""

    def __init__(self):
        self.lock = threading.Lock()
        self.transfers = {}

    def start(self, label, url):
        now = time.monotonic()
        with self.lock:
            self.transfers[threading.get_ident()] = [label, url, 0, now, now]

    def received(self, n):
        with self.lock:
            t = self.transfers.get(threading.get_ident())
            if t:
                t[2] += n
                t[4] = time.monotonic()

    def done(self):
        with self.lock:
            self.transfers.pop(threading.get_ident(), None)

    def describe(self, waiting=()):
        """A line for each transfer under way, and then one for each of WAITING, the
        labels of the jobs not done, that has none: between its retries, or not yet
        begun."""
        now = time.monotonic()
        with self.lock:
            rows = sorted(self.transfers.values())
        busy = {label for label, *_ in rows}
        return ([f"{label}: {url}, {got} bytes in {now - began:.0f}s, the last {now - last:.0f}s ago"
                 for label, url, got, began, last in rows] +
                [f"{label}: nothing in flight, between its retries or not begun"
                 for label in sorted(set(waiting) - busy)])


IN_FLIGHT = InFlight()

# PROGRESS IS SAID BY A THREAD OF ITS OWN, so an output nobody drains holds only it,
# never the watch that collects results and keeps the deadline. A daemon, so it
# holds no exit either.
PROGRESS_LINES = queue.Queue()


# THE OUTPUT, AS IT WAS WHEN THE RUN BEGAN: a duplicate of descriptor 1 of the
# run's own, or none when 1 was closed, so a file a worker opens later and is given
# descriptor 1 is never written to as the output.
try:
    OUT = os.dup(1)
except OSError:
    OUT = None


def say(line):
    """Write LINE to the output's own descriptor, whole. Never through sys.stdout: a
    write blocked there holds the stream's lock in C, where no signal handler can
    run, so a second writer would wait out every timer; a write to the descriptor is
    one the timer's signal interrupts."""
    if OUT is None:
        return
    data = (line + "\n").encode()
    while data:
        data = data[os.write(OUT, data):]


def say_progress():
    while True:
        line = PROGRESS_LINES.get()
        if isinstance(line, threading.Event):
            line.set()
            continue
        try:
            say(line)
        except OSError:
            pass


# HOW LONG A RUN THAT IS ENDING WAITS for its progress to be said: an output nobody drains
# holds the thread that says it, and holds the run's end no longer than this.
SAID_WAIT = 5


def progress_said():
    """Wait until every line of progress queued before this is written. The thread that
    writes them is a daemon, which the run's exit ends wherever it is, so a line queued
    last (why a file came from the archive's pool, say) was lost when the run ended first
    (#2403)."""
    said = threading.Event()
    PROGRESS_LINES.put(said)
    said.wait(SAID_WAIT)


threading.Thread(target=say_progress, daemon=True).start()
# THE SOURCE EACH WORKER THREAD IS FETCHING, for the transfers it starts.
LABEL = threading.local()


def retried(url, read):
    """READ applied to the response at URL, retried on what may pass; a 404 is final."""
    attempts, delay = getattr(LABEL, "patience", (ATTEMPTS, 2))
    for attempt in range(attempts):
        IN_FLIGHT.start(getattr(LABEL, "name", "?"), url)
        try:
            with urllib.request.urlopen(urllib.request.Request(url, headers={"User-Agent": "billet"}), timeout=TIMEOUT) as r:
                return read(r)
        except urllib.error.HTTPError as e:
            if e.code in (403, 404, 410):
                raise NotThere(f"{url}: HTTP {e.code}") from e
            if attempt == attempts - 1:
                raise Unreachable(f"{url}: HTTP {e.code}") from e
        except (urllib.error.URLError, TimeoutError, ConnectionError, http.client.HTTPException) as e:
            if attempt == attempts - 1:
                raise Unreachable(f"{url}: {e}") from e
        finally:
            IN_FLIGHT.done()
        time.sleep(delay)
        delay *= 2
    raise Unreachable(f"{url}: no answer")


def whole_answer(r):
    """Refuse, before any of its body is read, an answer other than 200: a 206 is a
    part, however exact its length."""
    if r.status != 200:
        raise ConnectionError(f"answered {r.status}, not the whole file")


def whole_body(r):
    """Refuse a body that ended before the length it declared: read1 answers with an
    empty read at the end of what arrived, where read would have refused, and a .dsc
    cut between its checksum rows still parses, naming fewer files."""
    if r.length:
        raise ConnectionError(f"the answer ended {r.length} bytes short of its declared length")


def get(url, complete=None):
    """The body at URL, for a description small enough to hold, retried unless
    COMPLETE, when given, says it is whole."""

    def whole(r):
        whole_answer(r)
        body = bytearray()
        while chunk := r.read1(1 << 16):
            body += chunk
            IN_FLIGHT.received(len(chunk))
        whole_body(r)
        if complete is not None and not complete(bytes(body)):
            raise ConnectionError("the answer ended before what it describes did")
        return bytes(body)

    return retried(url, whole)


def signed_whole(body):
    """A .dsc signed in line is whole only through its signature's end: Launchpad's
    are (measured 2026-11-30, hello 2.10-3), and a cut one parses all the same.
    Judged by whole lines, whatever their endings and blank lines around them, and
    never by an indented one, which is text: one is signed when any line opens a
    signed message, and whole only when its last line ends a signature that a line
    after the message's opening opened."""
    lines = [line.rstrip() for line in body.splitlines() if line.strip()]
    if b"-----BEGIN PGP SIGNED MESSAGE-----" not in lines:
        # A SIGNATURE'S LINES WITHOUT ITS MESSAGE'S OPENING are a signed message that
        # lost its start, not an unsigned one.
        return not (b"-----BEGIN PGP SIGNATURE-----" in lines or b"-----END PGP SIGNATURE-----" in lines)
    opened = lines.index(b"-----BEGIN PGP SIGNED MESSAGE-----")
    return (lines[-1] == b"-----END PGP SIGNATURE-----"
            and b"-----BEGIN PGP SIGNATURE-----" in lines[opened + 1:-1])


def dsc_whole(body):
    """A .dsc is whole when its signature is, and it names at least one file: an
    empty answer, or one cut before its checksums, names none, and is asked for
    again rather than refused once."""
    if not signed_whole(body):
        return False
    # WITH REPLACEMENTS, as an older Maintainer line in Latin-1 is no cut: a row a
    # replacement lands in is no digest, a length and a name, and is asked for again.
    try:
        dsc_files(body.decode("utf-8", "replace"))
    except Failure:
        return False
    return True


def save(directory, name, url, sha256, size=None, budget=False):
    """Download URL to DIRECTORY/NAME and keep it only if it is the file SHA256 and
    SIZE describe. Streamed: a source tarball can be half a gigabyte. With BUDGET and a
    SIZE, a transfer that has run its grace and would take longer than its budget to
    finish at the rate it has kept is given up as Slow."""
    if not SAFE.match(name):
        raise Failure(f"refusing the file name {name!r}")
    path = os.path.join(directory, name)

    def stream(r):
        whole_answer(r)
        digest, length = hashlib.sha256(), 0
        began = time.monotonic()
        with open(path + ".part", "wb") as f:
            # read1, WHICH ANSWERS WITH WHAT HAS ARRIVED: read waits for its whole
            # size, so a slow transfer would show no progress at all.
            while chunk := r.read1(1 << 16):
                digest.update(chunk)
                length += len(chunk)
                f.write(chunk)
                IN_FLIGHT.received(len(chunk))
                ran = time.monotonic() - began
                if budget and size is not None and length < size and ran >= SLOW_GRACE:
                    left = (size - length) * ran / length
                    if left > SLOW_BUDGET:
                        raise Slow(f"{url}: {length} of {size} bytes in {ran:.0f}s, {left / 60:.0f} more "
                                   f"minutes at that rate")
        whole_body(r)
        # SHORTER THAN ITS DESCRIPTION SAID is a download cut short, asked for again.
        if size is not None and length < size:
            raise ConnectionError(f"{name} ended at {length} of its {size} bytes")
        return digest.hexdigest(), length

    got, length = retried(url, stream)
    if got != sha256:
        os.remove(path + ".part")
        raise Failure(f"{name}: sha256 {got}, want {sha256}")
    if size is not None and length != size:
        os.remove(path + ".part")
        raise Failure(f"{name}: {length} bytes, want {size}")
    os.replace(path + ".part", path)


def file_sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        while chunk := f.read(1 << 20):
            digest.update(chunk)
    return digest.hexdigest()


SHA256_ROW = re.compile(r"^[ \t]+([0-9a-f]{64})[ \t]+([0-9]+)[ \t]+(\S+)[ \t]*$")
MD5_ROW = re.compile(r"^[ \t]+([0-9a-f]{32})[ \t]+([0-9]+)[ \t]+(\S+)[ \t]*$")
# WHAT MAY END A FIELD: the next field's name, as Debian Policy 5.1 spells one
# (printable ASCII but space and colon, not opening with # or -), a blank line, or
# the opening of the signature itself, whole.
FIELD_END = re.compile(r"^((?![#-])[!-9;-~]+:|\s*$|-----BEGIN PGP SIGNATURE-----\s*$)")


def field_rows(text, name, row_re):
    """The rows of the field NAME, each matched by ROW_RE, or a Failure for a row it
    does not match or a field that ends where no field can."""
    rows, inside = [], False
    for line in text.splitlines():
        # A FIELD'S NAME IN ANY CASE, as Debian Policy 5.1 reads one.
        if line.rstrip().lower() == name.lower() + ":":
            inside = True
            continue
        if inside and line[:1] in (" ", "\t"):
            row = row_re.match(line)
            if not row or not SAFE.match(row.group(3)):
                raise Failure(f"the .dsc has a {name} row this cannot read: {line.strip()[:80]!r}")
            rows.append((row.group(1), int(row.group(2)), row.group(3)))
            continue
        if inside and not FIELD_END.match(line):
            raise Failure(f"the .dsc's {name} field ends at a line that ends no field: {line.strip()[:80]!r}")
        inside = False
    return rows


def paragraph(text):
    """The control paragraph of a .dsc, signed or not, or a Failure when it is more
    than one: the text between a signed message's header and its signature, or the
    whole of an unsigned one, without the blank lines around it."""
    lines = text.splitlines()
    if lines and lines[0].rstrip() == "-----BEGIN PGP SIGNED MESSAGE-----":
        try:
            start = next(i for i, line in enumerate(lines) if not line.strip()) + 1
            end = next(i for i, line in enumerate(lines) if line.rstrip() == "-----BEGIN PGP SIGNATURE-----")
        except StopIteration:
            raise Failure("the .dsc is signed and has no header or no signature") from None
        lines = lines[start:end]
    while lines and not lines[0].strip():
        lines.pop(0)
    while lines and not lines[-1].strip():
        lines.pop()
    if any(not line.strip() for line in lines):
        raise Failure("the .dsc is more than one paragraph")
    return "\n".join(lines)


def dsc_files(text):
    """The (sha256, size, name) of each file a .dsc's Checksums-Sha256 names. A
    field's continuation line starts with a space or a tab, as Debian's own parser
    reads one, and each row is a digest, a length and a name, or the .dsc is not
    one this can trust to say what its source is.

    AND THE SAME FILES AS ITS Files FIELD, which every .dsc carries: a field cut short
    (a blank line between its rows, say, which ends a field) names fewer files than
    the other, and two fields that agree are one source's, whole."""
    # ONE PARAGRAPH, as a .dsc is: a blank line inside it ends one, so a break in
    # both lists at the same place, or a list on each side of a break, would
    # otherwise leave two lists that agree and name too few files.
    body = paragraph(text)
    sha256 = field_rows(body, "Checksums-Sha256", SHA256_ROW)
    if not sha256:
        raise Failure("the .dsc names no file under Checksums-Sha256")
    md5 = field_rows(body, "Files", MD5_ROW)
    if sorted((size, name) for _, size, name in sha256) != sorted((size, name) for _, size, name in md5):
        raise Failure("the .dsc's Checksums-Sha256 and Files fields do not name the same files")
    return sha256


def debian_source(directory, base, source, version, pool=False):
    """Fetch SOURCE at VERSION as its .dsc describes it, from the directory BASE, and
    with POOL, each file BASE did not answer from Ubuntu's archive's pool."""
    upstream = version.split(":", 1)[-1]
    dsc_name = f"{source}_{upstream}.dsc"
    dsc = get(base + urllib.parse.quote(dsc_name), dsc_whole)
    with open(os.path.join(directory, dsc_name), "wb") as f:
        f.write(dsc)
    for sha, size, name in dsc_files(dsc.decode("utf-8", "replace")):
        url = base + urllib.parse.quote(name)
        try:
            save(directory, name, url, sha, size, budget=pool)
        except Unreachable as first:
            if not pool:
                raise
            if isinstance(first, Slow):
                PROGRESS_LINES.put(f"fetch-image-sources: {getattr(LABEL, 'name', source)}: {first}; asking the "
                                   f"archive's pool for {name}")
            # THE SAME FILE, BY ITS DIGEST: save keeps only the bytes the .dsc names, and
            # a file of other bytes fails here as it would from Launchpad.
            for pooled in pool_urls(source, name):
                try:
                    save(directory, name, pooled, sha, size)
                    break
                except (NotThere, Unreachable):
                    continue
            else:
                if not isinstance(first, Slow):
                    raise Unreachable(f"{first}; and the archive's pool did not serve it under any component") \
                        from first
                # ONLY SLOW, AND THE POOL HAS IT NOT: Launchpad again, as patiently as
                # before there was a budget, under the deadline.
                save(directory, name, url, sha, size)


def pool_urls(source, name):
    """Where Ubuntu's archive's pool may hold NAME of SOURCE: under each component."""
    prefix = source[:4] if source.startswith("lib") else source[:1]
    return [f"{ARCHIVE}/pool/{component}/{prefix}/{urllib.parse.quote(source)}/{urllib.parse.quote(name)}"
            for component in COMPONENTS]


def launchpad(archive, source, version):
    return f"{LAUNCHPAD}/{archive}/+sourcefiles/{urllib.parse.quote(source)}/{urllib.parse.quote(version)}/"


def pgdg(source):
    prefix = source[:4] if source.startswith("lib") else source[:1]
    return f"{PGDG}/pool/main/{prefix}/{urllib.parse.quote(source)}/"


def temurin(directory, major, version):
    """Fetch Adoptium's source tarball for the Temurin MAJOR at the deb VERSION."""
    m = TEMURIN_VERSION.match(version)
    if not m or m.group(1) != major:
        raise Failure(f"temurin-{major}-jdk {version} is not a Temurin version this reads")
    security, patch, build = m.group(2), m.group(3), m.group(4)
    if major == "8":
        tag = f"jdk8u{security}-b{int(build):02d}"
        asset = f"OpenJDK8U-jdk-sources_8u{security}b{int(build):02d}.tar.gz"
    else:
        release = f"{major}.0.{security}" + (f".{patch}" if patch != "0" else "")
        tag = f"jdk-{release}+{build}"
        asset = f"OpenJDK{major}U-jdk-sources_{release}_{build}.tar.gz"
    base = f"{ADOPTIUM}/adoptium/temurin{major}-binaries/releases/download/{urllib.parse.quote(tag)}/"
    # A WHOLE DIGEST, or the answer is asked for again: one cut inside the digest
    # would be refused once, outside the retries.
    sums = get(base + asset + ".sha256.txt",
               lambda body: re.match(rb"^\s*[0-9a-f]{64}(\s|$)", body) is not None).decode("utf-8", "replace").split()
    if len(sums) < 1 or not re.match(r"^[0-9a-f]{64}$", sums[0]):
        raise Failure(f"{asset}.sha256.txt names no sha256")
    save(directory, asset, base + asset, sums[0])


def fetch(out, source, version, again=False):
    """Fetch SOURCE at VERSION into a directory of its own under OUT, and return the
    directory. AGAIN, in the final pass, empties what an earlier attempt left there
    and asks each file more patiently.

    THE WHOLE VERSION NAMES THE DIRECTORY, epoch included: two versions that differ
    only in their epoch are two sources, and sharing a directory would let one
    overwrite the other while both report success."""
    LABEL.name = f"{source} {version}"
    if not SAFE.match(source) or not re.match(r"^[0-9A-Za-z.+~:_-]+$", version):
        raise Failure(f"refusing the source {source!r} {version!r}")
    directory = os.path.join(out, f"{source}_{version}")
    if again:
        LABEL.patience = (FINAL_ATTEMPTS, FINAL_DELAY)
        if os.path.lexists(directory):
            shutil.rmtree(directory)
    os.makedirs(directory)
    t = TEMURIN.match(source)
    if t:
        temurin(directory, t.group(1), version)
    elif ".pgdg" in version:
        debian_source(directory, pgdg(source), source, version)
    elif source in PPAS and "ppa" in version:
        debian_source(directory, launchpad(PPAS[source], source, version), source, version)
    else:
        debian_source(directory, launchpad("ubuntu/+archive/primary", source, version), source, version, pool=True)
    return directory


def kernel(out, version, config, again=False):
    """Fetch the pinned Linux tarball and copy the configuration it was built with."""
    LABEL.name = f"guest-kernel {version}"
    with open(PIN) as f:
        pinned, sha = f.read().split()
    if version != pinned:
        raise Failure(f"the image's kernel is {version} and scripts/kernel/linux.pin pins {pinned}")
    directory = os.path.join(out, f"guest-kernel_{version}")
    if again:
        LABEL.patience = (FINAL_ATTEMPTS, FINAL_DELAY)
        if os.path.lexists(directory):
            shutil.rmtree(directory)
    os.makedirs(directory)
    save(directory, f"linux-{version}.tar.xz", f"{KERNEL}/linux-{version}.tar.xz", sha)
    shutil.copyfile(config, os.path.join(directory, "config"))
    return directory


def needed(manifest, reviewed):
    """The (source, version) pairs MANIFEST needs the source of, and those it would
    but for the review."""
    with open(manifest, encoding="utf-8") as f:
        lines = f.read().splitlines()
    if not lines or lines[0] != "package\tarchitecture\tversion\tsource\tsource_version\torigin\tlicense":
        raise Failure(f"{manifest} is not a source manifest")
    pairs, left = set(), set()
    for line in lines[1:]:
        cells = line.split("\t")
        if len(cells) != 7:
            raise Failure(f"{manifest}: malformed row {line!r}")
        license = cells[6]
        if license == "gnu" or (license == "unclassified" and cells[3] not in reviewed):
            pairs.add((cells[3], cells[4]))
        elif license == "unclassified":
            left.add((cells[3], cells[4]))
        elif license != "other":
            raise Failure(f"{manifest}: unknown license class {license!r}")
    return sorted(pairs), sorted(left - pairs)


def read_reviewed():
    """The sources reviewed by hand as under no GNU license."""
    reviewed = set()
    with open(REVIEWED, encoding="utf-8") as f:
        for n, line in enumerate(f.read().splitlines()):
            if n == 0 or not line:
                continue
            cells = line.split("\t")
            if len(cells) != 4 or not all(cells):
                raise Failure(f"{REVIEWED}: malformed row {line!r}")
            reviewed.add(cells[0])
    return reviewed


def main(argv):
    # A HARD STOP NOTHING CAN HOLD, from the run's start: whatever it says, a usage
    # or a refusal before a transfer included, goes to an output nobody may drain,
    # and a print there blocks, where a signal still ends the run.
    signal.signal(signal.SIGALRM, lambda *_: os._exit(HARD_STOP))
    # NOT `<=`: a setting that was not a number is NaN, which every comparison fails.
    clocks = (DEADLINE > 0, TIMEOUT > 0, PROGRESS > 0, GRACE >= 0, FINAL_WAIT >= 0, FINAL_DELAY >= 0,
              SLOW_GRACE >= 0, SLOW_BUDGET > 0)
    if len(argv) != 5 or not all(clocks) or not all(map(math.isfinite, (DEADLINE, TIMEOUT, PROGRESS, GRACE, FINAL_WAIT,
                                                                         FINAL_DELAY, SLOW_GRACE, SLOW_BUDGET))):
        signal.setitimer(signal.ITIMER_REAL, 10)
        if len(argv) != 5:
            print(__doc__.split("\n\n")[1], file=sys.stderr)
        else:
            print("fetch-image-sources: the deadline, the timeout, the progress interval and the slow budget must be "
                  "positive numbers, and the graces and the final pass's waits not negative", file=sys.stderr)
        return 2
    manifest, kernel_version, kernel_config, out = argv[1:]
    # ONE CLOCK FOR BOTH: the deadline that names what is fetching and the hard stop
    # a grace after it start together, so however long the setup takes, the first
    # always falls due before the second.
    signal.setitimer(signal.ITIMER_REAL, DEADLINE + GRACE)
    began = time.monotonic()
    try:
        pairs, reviewed = needed(manifest, read_reviewed())
    except (Failure, OSError) as e:
        print(f"fetch-image-sources: {e}", file=sys.stderr)
        return 1
    # A FRESH DIRECTORY: whatever an earlier run left in one, a partial download
    # or a source an older manifest needed, would be indexed and published.
    if os.path.exists(out) and os.listdir(out):
        print(f"fetch-image-sources: {out} is not empty", file=sys.stderr)
        return 1
    os.makedirs(out, exist_ok=True)

    fetched = []
    # NO `with`: leaving one joins every worker, and a worker blocked on a socket
    # would hold the deadline's exit for as long as it is blocked.
    pool = concurrent.futures.ThreadPoolExecutor(max_workers=8)
    total_jobs = len(pairs) + 1
    deadline = began + DEADLINE

    def drive(jobs):
        """Collect JOBS' results under the deadline, and answer each that failed, with
        its exception."""
        failed = []
        report = time.monotonic() + PROGRESS
        pending = set(jobs)
        while pending:
            now = time.monotonic()
            if now >= deadline:
                # A HARD EXIT, because a blocked worker cannot be stopped and the pool's
                # threads would keep the process alive past any return from here; and
                # whatever saying so raises, a closed pipe say, it still happens.
                try:
                    print(f"fetch-image-sources: passed its deadline of {DEADLINE / 60:.0f} minutes with "
                          f"{len(fetched)} of {total_jobs} sources done; still fetching:",
                          file=sys.stderr)
                    # A SOURCE BETWEEN ITS RETRIES HAS NOTHING IN FLIGHT, and is named by its job.
                    for line in IN_FLIGHT.describe(f"{jobs[job][0]} {jobs[job][1]}" for job in pending):
                        print(f"fetch-image-sources:   {line}", file=sys.stderr)
                    sys.stdout.flush()
                    sys.stderr.flush()
                finally:
                    os._exit(1)
            if now >= report:
                # HANDED TO THE PROGRESS THREAD, which alone waits on the output.
                PROGRESS_LINES.put(f"fetch-image-sources: {len(fetched)} of {total_jobs} sources done after "
                                   f"{(now - began) / 60:.0f} minutes; fetching:")
                for line in IN_FLIGHT.describe():
                    PROGRESS_LINES.put(f"fetch-image-sources:   {line}")
                report = now + PROGRESS
            done, pending = concurrent.futures.wait(pending, timeout=max(0.0, min(deadline, report) - now),
                                                    return_when=concurrent.futures.FIRST_COMPLETED)
            for job in done:
                source, version = jobs[job]
                try:
                    fetched.append((source, version, job.result()))
                # ANY EXCEPTION IS THAT SOURCE'S FAILURE: one escaping this loop would end
                # the deadline's watch, and the exit would then wait on the other workers.
                except Exception as e:  # noqa: BLE001
                    failed.append((source, version, e))
        return failed

    def submit(source, version, again):
        if source == "guest-kernel":
            return pool.submit(kernel, out, version, kernel_config, again)
        return pool.submit(fetch, out, source, version, again)

    failed = drive({submit(s, v, False): (s, v) for s, v in pairs + [("guest-kernel", kernel_version)]})
    # A FINAL PASS FOR WHAT DID NOT ANSWER, and only when nothing else failed: a file of
    # other bytes, or one not there, fails the run whatever a second asking brings. It
    # waits, more patiently asked, and all of it under the same deadline; with less room
    # left before it than twice its wait, the wait and as long again for the pass, none
    # is made and the run fails as it would have.
    if (failed and all(isinstance(e, Unreachable) for _, _, e in failed)
            and deadline - time.monotonic() >= 2 * FINAL_WAIT):
        wait = FINAL_WAIT
        PROGRESS_LINES.put(f"fetch-image-sources: {len(failed)} of {total_jobs} sources did not answer; asking them "
                           f"again in {wait / 60:.0f} minutes, each file over longer waits")
        time.sleep(wait)
        failed = drive({submit(s, v, True): (s, v) for s, v, _ in failed})
    pool.shutdown(wait=False)
    failures = [f"{'linux' if source == 'guest-kernel' else source} {version}: {e}" for source, version, e in failed]
    # THE HARD STOP HOLDS THROUGH SAYING WHAT FAILED, which a held output could block.
    if failures:
        for failure in sorted(failures):
            print(f"fetch-image-sources: {failure}", file=sys.stderr)
        print(f"fetch-image-sources: {len(failures)} of {total_jobs} sources could not be fetched and verified", file=sys.stderr)
        sys.stderr.flush()
        progress_said()
        return 1
    # THE NETWORK IS DONE: what follows reads only the disk.
    signal.setitimer(signal.ITIMER_REAL, 0)

    total, files = 0, 0
    rows = [(s, v, "reviewed", "-", "-", "-") for s, v in reviewed]
    try:
        for source, version, directory in fetched:
            for name in sorted(os.listdir(directory)):
                path = os.path.join(directory, name)
                size = os.path.getsize(path)
                total += size
                files += 1
                rows.append((source, version, "fetched", os.path.relpath(path, out), file_sha256(path), size))
        with open(os.path.join(out, "index.tsv"), "w", encoding="utf-8") as f:
            f.write("source\tversion\tstatus\tfile\tsha256\tsize\n")
            for row in sorted(rows):
                f.write("\t".join(str(c) for c in row) + "\n")
    except OSError as e:
        # A FAILURE SAID UNDER THE HARD STOP AGAIN, as every other one is.
        signal.setitimer(signal.ITIMER_REAL, GRACE or 60)
        print(f"fetch-image-sources: could not index what was fetched: {e}", file=sys.stderr)
        progress_said()
        return 1
    # THE WORK IS DONE AND WRITTEN: saying so is best-effort, and an output nobody
    # drains ends it as a success rather than holding it.
    signal.signal(signal.SIGALRM, lambda *_: os._exit(0))
    signal.setitimer(signal.ITIMER_REAL, GRACE or 60)
    progress_said()
    try:
        say(f"fetch-image-sources: {total_jobs} sources, {files} files, {total} bytes; {len(reviewed)} reviewed as needing none")
    except OSError:
        # A CLOSED OUTPUT, AS A HELD ONE, ends a run that is done as a success, and
        # before the interpreter's exit would try the same write again.
        os._exit(0)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
