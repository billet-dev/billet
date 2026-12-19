#!/bin/sh
# Runs INSIDE the container scripts/test-unit-sandboxes.sh starts, as root under
# systemd: installs the package, starts each strict unit with a stub ExecStart
# that exercises its command's paths inside the unit's sandbox, and judges from
# outside the sandbox where every write landed (#174).
#
# EVERY GATE IS AN if WITH AN EXPLICIT EXIT, never a `;` chain or a `!`-prefixed
# pipeline: under `set -e` both run on past a failure (billet-shell-gates).
set -eu

fail() {
    echo >&2
    echo "unit sandboxes FAILED: $*" >&2
    exit 1
}

# THROUGH apt, AS AN OPERATOR INSTALLS IT, so its dependencies (kmod and the
# rest) come with it; `dpkg -i` alone leaves it unconfigured. Through the
# container's apt helper, which test-unit-sandboxes.sh mounts, so its dependencies
# are fetched from one Ubuntu source at a time with the bootstrap's fallback and
# its install is run once (#2335).
if ! sh /usr/local/lib/billet-container-apt.sh install /tmp/billet.deb \
    >/tmp/apt.log 2>&1; then
    tail -30 /tmp/apt.log >&2
    fail "the package did not install"
fi

# THE PACKAGE'S ONE EXCEPTION TO ENABLING NOTHING is two timers, and one of them
# fires a unit under test; this run starts every unit itself.
systemctl disable --now billet-upgrade.timer billet-images-refresh.timer >/dev/null 2>&1 || true

# A HOST THAT RUNS BOTH ROLES AND BOOTS FIRECRACKER GUESTS, with a node
# certificate under /etc/billet/tls, so every strict unit's command has every
# path it can need, renewal's directory included. Nothing here is contacted:
# the App key is read and never used, and no cluster is reached. The bundle is
# issued by billet itself, before the node's configuration names it.
write_config() {
    cat >/etc/billet/billet.yaml <<EOF
server:
  listen: $1
  state_dir: /var/lib/billet/server
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: unit-sandboxes
  app_id: 1
  installation_id: 2
  private_key_path: /etc/billet/app-private-key.pem
node:
  name: unit-sandboxes
  server_addr: 127.0.0.1:7717
  provider: firecracker
  state_dir: /var/lib/billet/node
  lock_dir: /run/billet/locks
$2
  firecracker:
    kernel_image: /var/lib/billet/kernels/vmlinux
    bridge: billet0
  ceph:
    image_pool: billet-images
    cache_pool: billet-cache
tiers:
  - label: small
    provider: firecracker
    vcpu: 2
    memory: 4GiB
    image: ubuntu-2404-x64@verified
EOF
    chown root:billet /etc/billet/billet.yaml
    chmod 0640 /etc/billet/billet.yaml
}

printf 'a placeholder the units read and never use\n' >/etc/billet/app-private-key.pem
chown billet:billet /etc/billet/app-private-key.pem
chmod 0600 /etc/billet/app-private-key.pem

# A NODE WITH A CERTIFICATE DIALS A SERVER THAT SERVES mTLS, which a server
# listening on loopback alone does not, so the configuration that names the
# bundle binds the server beyond loopback (the node still dials 127.0.0.1).
write_config 127.0.0.1:7717 ""
if ! billet ca issue unit-sandboxes --config /etc/billet/billet.yaml --out /etc/billet/tls >/tmp/issue.log 2>&1; then
    cat /tmp/issue.log >&2
    fail "billet could not issue the node's certificate bundle"
fi
write_config 0.0.0.0:7717 "  tls:
    cert: /etc/billet/tls/node.crt
    key: /etc/billet/tls/node.key
    ca: /etc/billet/tls/ca.crt"

exercises=0
config=/etc/billet/billet.yaml
authority_lock=/var/lib/billet/authority.lock

# THE CONFIGURATION EVERY EXERCISE LOADS, loaded once first: a refusal here is
# the gate's own fixture, and must not read as a sandbox refusing a unit.
if ! billet local unit-paths --config "${config}" billet-node.service >/tmp/config-check 2>&1; then
    cat /tmp/config-check >&2
    fail "the gate's configuration does not load"
fi

# exercise_unit UNIT starts UNIT with only its ExecStart replaced by the
# exercise, judges from outside its sandbox where every write and lock landed,
# stops it, and judges that its locks outlived the stop. It answers 0, or 1
# with the reason in $why, and leaves no drop-in behind either way.
exercise_unit() {
    unit=$1
    why=

    # A FRESH MARKER EVERY EXERCISE: one an earlier, refused exercise left
    # behind would make this one's exclusive create fail for a reason that is
    # not the sandbox's.
    exercises=$((exercises + 1))
    marker=billet-unit-paths-gate-${exercises}

    # ONLY THE COMMAND IS REPLACED, and the unit stays active once it has run,
    # because its stop removes the runtime directories it declares, markers and
    # all, before anything outside could look.
    mkdir -p "/etc/systemd/system/${unit}.d"
    cat >"/etc/systemd/system/${unit}.d/50-unit-sandbox-stub.conf" <<EOF
[Service]
Type=oneshot
RemainAfterExit=yes
Restart=no
ExecStart=
ExecStart=/usr/bin/billet local unit-paths --config ${config} --exercise --marker ${marker} ${unit}
EOF
    systemctl daemon-reload

    # WHERE EACH WRITE AND LOCK MUST LAND, from the same declaration, read
    # outside the sandbox.
    if ! billet local unit-paths --config "${config}" "${unit}" >/tmp/paths 2>&1; then
        cat /tmp/paths >&2
        why="billet could not say which paths ${unit} needs"
        unstub "${unit}"
        return 1
    fi

    # A LOCK FILE ALREADY THERE PROVES NOTHING ABOUT THIS START, so each is
    # removed first (every unit is stopped, so nothing holds one) and must be
    # back once the unit has run. The host's authority lock stays: the
    # package's `local prepare` made it, its presence is what makes this a
    # prepared host, and only the exercise inside the sandbox proves it
    # reachable.
    while read -r access path rest; do
        case "${access}:${rest}" in
            lock:*"could not tell"*) ;;
            lock:*) [ "${path}" = "${authority_lock}" ] || rm -f "${path}" ;;
        esac
    done </tmp/paths

    # WHAT THIS START LOGGED, never an earlier exercise's: a refusal left in the
    # journal by another run would otherwise read as this one's reason. journald
    # is synced on both sides, since a unit's exit says nothing about whether
    # its output has been written: before, so the cursor is past everything
    # earlier, and after, so the read holds everything this start said.
    if ! journalctl --sync; then
        why="journald could not be synced before ${unit} started"
        unstub "${unit}"
        return 1
    fi
    cursor=$(journalctl -n 1 --show-cursor -o cat --no-pager 2>/dev/null | sed -n 's/^-- cursor: //p')
    if [ -z "${cursor}" ]; then
        why="journald gave no cursor before ${unit} started, so this start's log could not be told from an earlier one's"
        unstub "${unit}"
        return 1
    fi

    started=0
    if systemctl start "${unit}"; then
        started=1
    fi

    if ! journalctl --sync; then
        why="journald could not be synced after ${unit} ran"
        unstub "${unit}"
        return 1
    fi

    result=$(systemctl show --property=Result --value "${unit}")
    status=$(systemctl show --property=ExecMainStatus --value "${unit}")
    journalctl -u "${unit}" -o cat --no-pager --after-cursor "${cursor}" >/tmp/journal 2>&1 || true
    grep -E '^(ok|REFUSED) ' /tmp/journal || true
    refused=$(grep -E '^REFUSED ' /tmp/journal | tr '\n' ' ' || true)

    if [ "${started}" -ne 1 ] || [ "${result}" != success ]; then
        tail -20 /tmp/journal >&2
        why="${unit} did not start and succeed under its sandbox (Result=${result}, status=${status}) ${refused}"
        unstub "${unit}"
        return 1
    fi

    # Judged outside the sandbox: a shared directory must hold the marker the
    # unit wrote and a private one must not, and every lock must be a file on
    # the host, or the exercise wrote or locked somewhere the command does not
    # expect.
    writes=0
    : >/tmp/locks
    while read -r access path rest; do
        case "${access}" in
            write)
                if [ ! -f "${path}/${marker}" ]; then
                    why="${unit} wrote in ${path} inside its sandbox, and the host's ${path} has no trace of it"
                    unstub "${unit}"
                    return 1
                fi
                rm -f "${path}/${marker}"
                writes=$((writes + 1))
                ;;
            private)
                if [ -e "${path}/${marker}" ]; then
                    why="${unit}'s private ${path} is the host's: its write reached ${path}/${marker}"
                    unstub "${unit}"
                    return 1
                fi
                ;;
            lock)
                case "${rest}" in *"could not tell"*) continue ;; esac
                if [ ! -f "${path}" ]; then
                    why="${unit} took the lock ${path} inside its sandbox, and the host has no such file"
                    unstub "${unit}"
                    return 1
                fi
                echo "${path}" >>/tmp/locks
                ;;
        esac
    done </tmp/paths

    if [ "${writes}" -eq 0 ]; then
        why="${unit} declares nowhere it writes, so nothing was judged"
        unstub "${unit}"
        return 1
    fi

    # THE NODE OPENS BENEATH A ROOT FOLLOWING NO LINK, as a suspension's scratch is (#2071): its
    # exercise must have done so under the unit's own filters, or a dropped declaration would leave
    # this gate green while the open it guards went untried.
    if [ "${unit}" = billet-node.service ] && ! grep -Eq '^ok +no-links +/tmp$' /tmp/journal; then
        why="${unit} did not open /tmp beneath the root, following no link, under its sandbox"
        unstub "${unit}"
        return 1
    fi

    if ! systemctl stop "${unit}"; then
        why="${unit} could not be stopped after its exercise"
        unstub "${unit}"
        return 1
    fi

    # A LOCK OUTLIVES THE UNIT THAT TOOK IT (#175): a stop that removed a lock's
    # directory under it would let the next locker take a fresh file at the
    # same name.
    while read -r lock; do
        if [ ! -f "${lock}" ]; then
            why="${unit}'s stop removed ${lock}, so the next locker would lock a different file"
            unstub "${unit}"
            return 1
        fi
    done </tmp/locks

    unstub "${unit}"
    echo "ok   ${unit}: its sandbox permits every path its command needs (${writes} writes judged, its locks outlive its stop)"
    return 0
}

# unstub stops UNIT if it is up, removes the stub drop-in, and removes every
# marker this exercise may have left, whichever way it ended.
unstub() {
    systemctl stop "$1" >/dev/null 2>&1 || true
    systemctl reset-failed "$1" >/dev/null 2>&1 || true
    rm -rf "/etc/systemd/system/$1.d"
    systemctl daemon-reload
    if billet local unit-paths --config "${config}" "$1" >/tmp/cleanup-paths 2>/dev/null; then
        while read -r access path _; do
            [ "${access}" = write ] && rm -f "${path}/${marker}"
        done </tmp/cleanup-paths
    fi
    return 0
}

# THE UNITS ARE BILLET'S TO NAME, in the order a fresh host runs them (the
# server first: the node on a host that runs both claims the identity the server
# founded in its directory, which the node's own sandbox cannot write; then the
# node, and then the units the timers `billet local up` enables last start).
# A strict unit billet declares is started here; one it does not is refused by
# TestEveryStrictUnitDeclaresItsPaths before a package is built.
if ! billet local unit-paths --units >/tmp/units 2>&1; then
    cat /tmp/units >&2
    fail "billet could not say which units it declares"
fi

[ -s /tmp/units ] || fail "billet declares no unit"

while read -r unit <&3; do
    if ! systemctl cat "${unit}" >/dev/null 2>&1; then
        fail "${unit} is not installed by the package"
    fi

    if ! exercise_unit "${unit}"; then
        fail "${why}"
    fi
done 3</tmp/units

# THE GATE CAN FAIL, and on the two incidents it exists for. Each is the shipped
# billet-images-refresh.service with one fix reverted, installed over the
# package's and refused, then the package's put back: #169 (its private staging
# directory named in ReadWritePaths), #176 (no writable /run/billet/locks) and
# #175 (the lock directory not preserved across its stop).
shipped=/usr/lib/systemd/system/billet-images-refresh.service
cp "${shipped}" /tmp/images-refresh.service
for incident in 169 176 175; do
    case "${incident}" in
        169) sed 's#^ReadWritePaths=/var/lib/billet -/srv/jailer$#& /var/tmp/billet-images#' /tmp/images-refresh.service >"${shipped}" ;;
        176) sed '/^RuntimeDirectory=billet\/locks$/d; /^RuntimeDirectoryMode=/d; /^RuntimeDirectoryPreserve=/d' /tmp/images-refresh.service >"${shipped}" ;;
        175) sed '/^RuntimeDirectoryPreserve=yes$/d' /tmp/images-refresh.service >"${shipped}" ;;
    esac

    if cmp -s "${shipped}" /tmp/images-refresh.service; then
        cp /tmp/images-refresh.service "${shipped}"
        fail "#${incident}'s revert did not change the shipped unit, so it proves nothing"
    fi

    systemctl daemon-reload
    if exercise_unit billet-images-refresh.service; then
        cp /tmp/images-refresh.service "${shipped}"
        fail "the gate passed billet-images-refresh.service with #${incident}'s fix reverted"
    fi

    # REFUSED FOR ITS OWN REASON, or the refusal proves nothing about the check
    # that should have made it: systemd's namespace setup for #169, the probe
    # lock under the read-only /run for #176, the lock gone after the stop for
    # #175.
    case "${incident}" in
        169) expected="status=226" ;;
        176) expected="/run/billet/locks/billet-imageverify-" ;;
        175) expected="stop removed /run/billet/locks/" ;;
    esac
    case "${why}" in
        *"${expected}"*) ;;
        *)
            cp /tmp/images-refresh.service "${shipped}"
            fail "#${incident}'s revert was refused, but not for the reason it reverts (want ${expected}): ${why}"
            ;;
    esac
    echo "ok   #${incident}'s revert is refused for its reason: ${why}"

    cp /tmp/images-refresh.service "${shipped}"
    systemctl daemon-reload
    # A REVERT THAT REMOVED THE LOCK DIRECTORY leaves it gone for the next one,
    # as on a host; it is made again the way the package's tmpfiles entry does.
    systemd-tmpfiles --create /usr/lib/tmpfiles.d/billet.conf
done

# THE BROWSER GATEWAY, billet-gateway, STARTED FOR REAL (ADR-057): it needs nothing of
# GitHub's and contacts nothing at its start, so its own command runs under its own
# sandbox, and each refusal its unit makes is proved by its effect, read from outside:
# what its namespace holds, and what a process in its cgroup may dial. Then each
# refusal's directive is removed from the shipped unit in turn, and the gate must refuse
# the unit for that directive's reason, so no check here holds by accident.
gateway_address=$(hostname -I | tr ' ' '\n' | grep -v -e '^127\.' -e ':' -e '^$' | head -n 1)
if [ -z "${gateway_address}" ]; then
    fail "the container has no address of its own for the gateway to listen on"
fi

if ! id billet-gateway >/dev/null 2>&1; then
    fail "the package did not make the billet-gateway account"
fi

# A REMOTE CONTROL CHANNEL ADMITTING ONE NODE, which the reload below removes
# (#2200): its key a digest of nothing, since nothing dials it here.
cat >/etc/billet-gateway/gateway.yaml <<EOF
listen: ${gateway_address}:3128
state_dir: /var/lib/billet-gateway
control_socket: /run/billet-gateway/control.sock
node_uid: 0
resolvers: [1.1.1.1:53]
deny: []
control_listen: ${gateway_address}:7443
nodes:
  - name: sandbox-a
    keys: [aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa]
EOF
chown root:billet-gateway /etc/billet-gateway/gateway.yaml
chmod 0640 /etc/billet-gateway/gateway.yaml

mkdir -p /run/billet /srv/jailer
for path in /var/lib/billet/gateway-sandbox-probe /run/billet/gateway-sandbox-probe /srv/jailer/gateway-sandbox-probe; do
    : >"${path}"
done
for path in /etc/billet/billet.yaml /etc/billet/app-private-key.pem /var/lib/billet/gateway-sandbox-probe /run/billet/gateway-sandbox-probe /srv/jailer/gateway-sandbox-probe; do
    if [ ! -e "${path}" ]; then
        fail "${path} is not on the host, so its absence in the gateway's namespace would prove nothing"
    fi
done
if [ ! -s /etc/hosts ]; then
    fail "the host's /etc/hosts is empty, so the gateway's would prove nothing"
fi

# gateway_sandbox starts the gateway and judges each refusal, setting why and
# answering 1 at the first that does not hold; the gateway is stopped either way.
gateway_sandbox() {
    why=
    systemctl stop billet-gateway.service billet-gateway.socket >/dev/null 2>&1 || true

    if ! systemctl start billet-gateway.socket billet-gateway.service; then
        journalctl -u billet-gateway.service -o cat --no-pager | tail -20 >&2
        why="billet-gateway did not start under its sandbox"
        return 1
    fi

    # Type=notify: active means it said READY=1, once both listeners were bound.
    if [ "$(systemctl show --property=ActiveState --value billet-gateway.service)" != active ]; then
        why="billet-gateway is not active under its sandbox"
        gateway_stop
        return 1
    fi

    key=/var/lib/billet-gateway/key.pem
    if [ "$(stat -c '%U %a' "${key}" 2>/dev/null)" != "billet-gateway 600" ]; then
        why="the gateway's key is not billet-gateway's alone at ${key}: $(stat -c '%U %a' "${key}" 2>&1)"
        gateway_stop
        return 1
    fi

    if [ "$(stat -c '%U %a' /run/billet-gateway 2>/dev/null)" != "root 755" ]; then
        why="the gateway's socket directory is not root's 0755, which a node's proof requires"
        gateway_stop
        return 1
    fi

    pid=$(systemctl show --property=MainPID --value billet-gateway.service)
    if [ -z "${pid}" ] || [ "${pid}" = 0 ]; then
        why="systemd names no main process for billet-gateway"
        gateway_stop
        return 1
    fi

    # ITS HOST'S ADDRESSES READ UNDER ITS SANDBOX, which its refusals dial: its
    # start counts them, and the container has one of its own beside loopback.
    # Without AF_NETLINK it reads none (measured 2026-12-17, systemd 255).
    if ! journalctl --sync; then
        why="journald could not be synced after billet-gateway started"
        gateway_stop
        return 1
    fi
    if ! served=$(journalctl -u billet-gateway.service _PID="${pid}" -o cat --no-pager); then
        why="billet-gateway's log could not be read"
        gateway_stop
        return 1
    fi
    case "${served}" in
        *"cannot read its host's addresses"* | *"host_addresses=0 "*)
            why="billet-gateway could not read its host's addresses under its sandbox"
            gateway_stop
            return 1
            ;;
        *"host_addresses="*) ;;
        *)
            why="billet-gateway's start said nothing of its host's addresses"
            gateway_stop
            return 1
            ;;
    esac

    # A RELOAD UNDER ITS SANDBOX (#2200): its ExecReload checks the file, then
    # signals the one process, which reads it again and keeps serving, never a
    # restart and never an end. The reload drops the one node the file listed,
    # and its log after the cursor says the gateway removed it, which only its
    # remote admission's replacement writes.
    if ! cp /etc/billet-gateway/gateway.yaml /tmp/billet-gateway.yaml.kept; then
        why="the gateway's file could not be kept for its reload"
        gateway_stop
        return 1
    fi
    if ! sed '/^nodes:$/,$d' /tmp/billet-gateway.yaml.kept >/etc/billet-gateway/gateway.yaml; then
        gateway_restore_file
        why="the gateway's file could not be changed for its reload"
        gateway_stop
        return 1
    fi
    # CHANGED, as cmp says: 1 is different, 0 the same, anything else could not tell.
    status=0
    cmp -s /etc/billet-gateway/gateway.yaml /tmp/billet-gateway.yaml.kept || status=$?
    if [ "${status}" -ne 1 ]; then
        gateway_restore_file
        why="the gateway's file was not changed for its reload (cmp ${status})"
        gateway_stop
        return 1
    fi
    if ! cursor=$(journal_cursor) || [ -z "${cursor}" ]; then
        why="journald gave no cursor before billet-gateway's reload"
        gateway_restore_file
        gateway_stop
        return 1
    fi
    if ! systemctl reload billet-gateway.service; then
        why="systemctl reload billet-gateway failed under its sandbox"
        gateway_restore_file
        gateway_stop
        return 1
    fi
    reloaded=""
    for _ in $(seq 1 50); do
        journalctl --sync >/dev/null 2>&1 || true
        if log=$(journalctl -u billet-gateway.service _PID="${pid}" --after-cursor="${cursor}" -o cat --no-pager); then
            case "${log}" in
                *"the gateway's reload read its file, and admits its nodes"*"removed=[sandbox-a]"*)
                    reloaded=yes
                    break
                    ;;
            esac
        fi
        sleep 0.1
    done
    if [ -z "${reloaded}" ] || [ "$(systemctl show --property=MainPID --value billet-gateway.service)" != "${pid}" ] ||
        [ "$(systemctl show --property=ActiveState --value billet-gateway.service)" != active ]; then
        why="billet-gateway did not take a reload removing its node in the process that serves: reloaded '${reloaded}', main pid $(systemctl show --property=MainPID --value billet-gateway.service), want ${pid}"
        gateway_restore_file
        gateway_stop
        return 1
    fi

    # A RELOAD OF A FILE THAT IS NOT ONE FAILS, by the check's own refusal,
    # rather than reporting a reload the gateway did not take: its revocation
    # would otherwise read as done. The serving process is left as it was.
    if ! cursor=$(journal_cursor) || [ -z "${cursor}" ] || ! echo "not_a_key: 1" >>/etc/billet-gateway/gateway.yaml; then
        why="the gateway's file could not be broken for its refused reload"
        gateway_restore_file
        gateway_stop
        return 1
    fi
    if systemctl reload billet-gateway.service; then
        why="a reload of a file the gateway does not take succeeded"
        gateway_restore_file
        gateway_stop
        return 1
    fi
    if ! gateway_restore_file; then
        why="the gateway's file could not be put back after its refused reload"
        gateway_stop
        return 1
    fi
    if ! journalctl --sync || ! refused=$(journalctl -u billet-gateway.service --after-cursor="${cursor}" -o cat --no-pager); then
        why="billet-gateway's log of its refused reload could not be read"
        gateway_stop
        return 1
    fi
    case "${refused}" in
        *"billet gateway check:"*"not_a_key"*) ;;
        *)
            why="a refused reload failed, but not by the check's refusal of the field it lacks"
            gateway_stop
            return 1
            ;;
    esac
    if [ "$(systemctl show --property=MainPID --value billet-gateway.service)" != "${pid}" ] ||
        [ "$(systemctl show --property=ActiveState --value billet-gateway.service)" != active ]; then
        why="a refused reload did not leave billet-gateway serving in the same process"
        gateway_stop
        return 1
    fi

    # ITS OWN FILE IS IN ITS NAMESPACE, so the absences below are its view's and
    # not a failed look.
    if ! nsenter -t "${pid}" -m test -s /etc/billet-gateway/gateway.yaml; then
        why="billet-gateway's own gateway.yaml could not be seen in its namespace, so no absence there proves anything"
        gateway_stop
        return 1
    fi

    # NONE OF BILLET'S STATE IN ITS NAMESPACE, even to root there.
    for path in /etc/billet/billet.yaml /etc/billet/app-private-key.pem /var/lib/billet/gateway-sandbox-probe /run/billet/gateway-sandbox-probe /srv/jailer/gateway-sandbox-probe; do
        if nsenter -t "${pid}" -m test -e "${path}"; then
            why="${path} is in billet-gateway's namespace"
            gateway_stop
            return 1
        fi
    done

    # AN EMPTY /etc/hosts, where the host's names something.
    hosts=$(nsenter -t "${pid}" -m cat /etc/hosts | wc -c)
    if [ "${hosts}" -ne 0 ]; then
        why="billet-gateway reads an /etc/hosts of ${hosts} bytes, want none"
        gateway_stop
        return 1
    fi

    # NO LOOPBACK BY IP: a dial to an empty loopback port from a process put into
    # its cgroup is never answered, where outside it is refused at once.
    # IPAddressDeny drops the packets rather than failing the call, so the denied
    # dial waits until it is given up (measured 2026-12-12, systemd 255:
    # "Connection timed out", never EPERM); ten seconds bound the wait, and an
    # answer of any kind fails the gate.
    cgroup=/sys/fs/cgroup$(systemctl show --property=ControlGroup --value billet-gateway.service)
    if [ ! -w "${cgroup}/cgroup.procs" ]; then
        why="billet-gateway's cgroup ${cgroup} could not be entered"
        gateway_stop
        return 1
    fi
    outside=$(bash -c 'exec 3<>/dev/tcp/127.0.0.1/9' 2>&1 || true)
    status=0
    inside=$(timeout -k 2 10 bash -c 'echo $$ >"$1/cgroup.procs" && exec bash -c "exec 3<>/dev/tcp/127.0.0.1/9"' _ "${cgroup}" 2>&1) || status=$?
    case "${outside}" in
        *"Connection refused"*) ;;
        *)
            why="a dial to loopback outside the gateway's cgroup was not refused by an empty port: ${outside}"
            gateway_stop
            return 1
            ;;
    esac
    case "${status}:${inside}" in
        124:* | 137:* | *"timed out"* | *"Operation not permitted"*) ;;
        *)
            why="a dial to loopback inside billet-gateway's cgroup was answered (status ${status}): ${inside}"
            gateway_stop
            return 1
            ;;
    esac

    gateway_stop
    return 0
}

gateway_stop() {
    systemctl stop billet-gateway.service billet-gateway.socket >/dev/null 2>&1 || true
}

# gateway_restore_file puts back the file the reload exercise kept, so the next
# start of the gateway reads the one it was started on, answering whether it did.
gateway_restore_file() {
    cp /tmp/billet-gateway.yaml.kept /etc/billet-gateway/gateway.yaml &&
        cmp -s /tmp/billet-gateway.yaml.kept /etc/billet-gateway/gateway.yaml
}

# journal_cursor prints journald's cursor now, once journald is synced, and
# answers 1 where either could not be had: journalctl's own status is judged,
# never sed's at the end of a pipe.
journal_cursor() {
    journalctl --sync || return 1
    out=$(journalctl -n 1 --show-cursor -o cat --no-pager) || return 1
    printf '%s\n' "${out}" | sed -n 's/^-- cursor: //p'
}

if ! gateway_sandbox; then
    fail "${why}"
fi
echo "ok   billet-gateway ran under its sandbox: its key its own, none of billet's state, an empty /etc/hosts, no loopback"

gateway_unit=/usr/lib/systemd/system/billet-gateway.service
cp "${gateway_unit}" /tmp/billet-gateway.service
for directive in InaccessiblePaths BindReadOnlyPaths IPAddressDeny AF_NETLINK ExecReload-check; do
    case "${directive}" in
        AF_NETLINK) sed "s/^\(RestrictAddressFamilies=.*\) AF_NETLINK$/\1/" /tmp/billet-gateway.service >"${gateway_unit}" ;;
        ExecReload-check) sed "/^ExecReload=\/usr\/bin\/billet gateway check /d" /tmp/billet-gateway.service >"${gateway_unit}" ;;
        *) sed "/^${directive}=/d" /tmp/billet-gateway.service >"${gateway_unit}" ;;
    esac
    # CHANGED, as cmp says: 1 is different, 0 the same, anything else could not tell.
    status=0
    cmp -s "${gateway_unit}" /tmp/billet-gateway.service || status=$?
    if [ "${status}" -ne 1 ]; then
        cp /tmp/billet-gateway.service "${gateway_unit}"
        if [ "${status}" -eq 0 ]; then
            fail "removing ${directive} did not change the shipped billet-gateway.service, so it proves nothing"
        fi
        fail "whether removing ${directive} changed the shipped billet-gateway.service could not be told (cmp ${status})"
    fi
    systemctl daemon-reload

    if gateway_sandbox; then
        cp /tmp/billet-gateway.service "${gateway_unit}"
        fail "the gate passed billet-gateway.service without ${directive}"
    fi

    case "${directive}" in
        InaccessiblePaths) expected="is in billet-gateway's namespace" ;;
        BindReadOnlyPaths) expected="reads an /etc/hosts of" ;;
        IPAddressDeny) expected="inside billet-gateway's cgroup was answered" ;;
        AF_NETLINK) expected="could not read its host's addresses" ;;
        ExecReload-check) expected="a reload of a file the gateway does not take succeeded" ;;
    esac
    case "${why}" in
        *"${expected}"*) ;;
        *)
            cp /tmp/billet-gateway.service "${gateway_unit}"
            fail "billet-gateway without ${directive} was refused, but not for its reason (want ${expected}): ${why}"
            ;;
    esac
    echo "ok   billet-gateway without ${directive} is refused for its reason: ${why}"

    cp /tmp/billet-gateway.service "${gateway_unit}"
    systemctl daemon-reload
done
rm -f /var/lib/billet/gateway-sandbox-probe /run/billet/gateway-sandbox-probe /srv/jailer/gateway-sandbox-probe

# AN UPGRADE RESTARTS A RUNNING GATEWAY ONTO ITS NEW BINARY, and starts none: the
# package installed again over itself, as an upgrade runs its scripts, leaves a
# stopped gateway stopped and a running one running under a new process.
if ! timeout -k 10 300 dpkg -i /tmp/billet.deb >/tmp/reinstall.log 2>&1; then
    tail -20 /tmp/reinstall.log >&2
    fail "the package did not install over itself"
fi
if systemctl is-active --quiet billet-gateway.service; then
    fail "an upgrade started billet-gateway, which was stopped"
fi
if ! systemctl start billet-gateway.socket billet-gateway.service; then
    fail "billet-gateway did not start before the upgrade"
fi
before=$(systemctl show --property=MainPID --value billet-gateway.service)
if ! timeout -k 10 300 dpkg -i /tmp/billet.deb >/tmp/reinstall.log 2>&1; then
    tail -20 /tmp/reinstall.log >&2
    fail "the package did not install over itself with the gateway running"
fi
after=$(systemctl show --property=MainPID --value billet-gateway.service)
if ! systemctl is-active --quiet billet-gateway.service || [ "${after}" = 0 ] || [ "${after}" = "${before}" ]; then
    fail "an upgrade did not restart the running billet-gateway (main process ${before}, then ${after})"
fi
echo "ok   an upgrade restarts a running billet-gateway (${before} -> ${after}) and starts a stopped one never"
gateway_stop

# THE PACKAGE'S REMOVAL STOPS AND DISABLES A RUNNING, ENABLED GATEWAY, last of
# all, once nothing of the node's is left to drain; this is the run's last act,
# since the package is gone after it.
if ! systemctl enable --now billet-gateway.socket billet-gateway.service >/dev/null 2>&1; then
    fail "billet-gateway could not be enabled before the removal"
fi
if ! timeout -k 10 300 dpkg -r billet >/tmp/remove.log 2>&1; then
    tail -20 /tmp/remove.log >&2
    fail "the package could not be removed with billet-gateway running"
fi
for unit in billet-gateway.service billet-gateway.socket; do
    if systemctl is-active --quiet "${unit}"; then
        fail "the package's removal left ${unit} active"
    fi
    # -L as well as -e: the removal takes the unit file a link left behind points to, and a
    # dangling link is no file to -e, though a reinstall would enable the unit again by it.
    wants_socket=/etc/systemd/system/sockets.target.wants/${unit}
    wants_multi=/etc/systemd/system/multi-user.target.wants/${unit}
    if [ -L "${wants_socket}" ] || [ -e "${wants_socket}" ] || [ -L "${wants_multi}" ] || [ -e "${wants_multi}" ]; then
        fail "the package's removal left ${unit} enabled"
    fi
done
echo "ok   the package's removal stops and disables a running, enabled billet-gateway"

echo "unit sandboxes: every strict unit started under its own sandbox and reached what its command needs, billet-gateway ran under its own and goes with the package, and #169, #175 and #176 are refused"
