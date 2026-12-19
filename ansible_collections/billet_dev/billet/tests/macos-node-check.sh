#!/bin/sh
# The macos_node role, as converges that must each end the right way.
#
# WHY A GATE OF ITS OWN: the role's whole value is an order (check the
# candidate, drain, replace, bring up) and its refusals, and no other suite
# gives a Mac a billet_config, so every one of them could be deleted with
# everything green. It runs on Linux against a fake billet that records its
# argv and what the configuration held at each call, with the role's
# platform, paths and PATH pointed at the fakes.
#
# What this cannot prove, stated: launchd, tart and the real `local up` and
# `local down` on a Mac; the reference deployment's Mac proves those, and
# cmd/billet's own tests prove the commands.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
. "$here/connector-check-lib.sh"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM
mkdir -p "$work/bin"

# THE FAKE BILLET judges nothing: each exit status is the case's to choose, and
# every call records its argv and the configuration's content at that moment,
# which is what proves the drain ran against the configuration the node was
# running and the check against the candidate.
cat >"$work/bin/billet" <<'EOF'
#!/bin/sh
printf 'billet %s\n' "$*" >>"$BILLET_FAKE_CALLS"
config=""; prev=""
for a in "$@"; do
    [ "$prev" = --config ] && config=$a
    prev=$a
done
case "$1 ${2:-}" in
    "check "*)
        cp "$config" "$BILLET_FAKE_STATE/checked" 2>/dev/null || :
        # WHETHER A CONFIGURED TART STORE'S DIRECTORY WAS THERE when the candidate was checked (#1460).
        if [ -n "${BILLET_FAKE_STORE:-}" ] && [ -d "$BILLET_FAKE_STORE" ]; then
            : >"$BILLET_FAKE_STATE/store-at-check"
        fi
        echo "config   $config"
        [ "${BILLET_FAKE_CHECK_RC:-0}" = 0 ] || echo "node: tart: the tart binary is not installed"
        exit "${BILLET_FAKE_CHECK_RC:-0}"
        ;;
    "local down")
        cp "$config" "$BILLET_FAKE_STATE/at-down" 2>/dev/null || :
        [ "${BILLET_FAKE_DOWN_RC:-0}" = 0 ] || { echo "stop     sh.billet.node did not stop" >&2; exit "$BILLET_FAKE_DOWN_RC"; }
        rm -f "$BILLET_FAKE_STATE/running"
        echo "stop     sh.billet.node"
        ;;
    "node config-change")
        # FROM THE FIXTURES THE GO TEST WRITES, or the failure of a release
        # without the verb: the role must read that as the drain.
        # A broken answer (half of one, none, or keep from a failed call) must
        # be read as the drain too, never fail the converge.
        case "${BILLET_FAKE_VERDICT:-restart}" in
            absent)
                echo "billet: unknown command \"config-change\"" >&2
                exit 2
                ;;
            truncated) head -c 20 "$BILLET_FAKE_FIXTURES/node-config-change/keep.json" ;;
            empty) : ;;
            failed-keep)
                cat "$BILLET_FAKE_FIXTURES/node-config-change/keep.json"
                exit 1
                ;;
            *) cat "$BILLET_FAKE_FIXTURES/node-config-change/${BILLET_FAKE_VERDICT:-restart}.json" ;;
        esac
        ;;
    "node tart-store")
        # THE STORE ACCEPTED AFTER THE DRAIN (#1460), with the configuration
        # installed by then, or refused as the case asks.
        # An installed billet from before the command refuses its word.
        [ -z "${BILLET_FAKE_ACCEPT_OLD:-}" ] || { echo "billet: unexpected argument \"tart-store\"" >&2; exit 1; }
        if [ -f "$BILLET_FAKE_STATE/running" ]; then
            case " $* " in
                *" --if-stopped "*) echo "The node is running, so on the tart store it recorded; nothing to accept."; exit 0 ;;
                *) echo "billet node tart-store accept: the node is running; stop it first" >&2; exit 1 ;;
            esac
        fi
        cp "$config" "$BILLET_FAKE_STATE/at-accept" 2>/dev/null || :
        # A REFUSAL THAT MENTIONS THE OLDER BILLET'S WORDS, which is still a refusal.
        [ -z "${BILLET_FAKE_ACCEPT_NAMING:-}" ] || { echo "billet: unexpected argument \"tart-store\" names /Volumes/x, which holds billet's billet-x" >&2; exit 1; }
        [ "${BILLET_FAKE_ACCEPT_RC:-0}" = 0 ] || { echo "billet node tart-store accept: the host runs billet's billet-x" >&2; exit "$BILLET_FAKE_ACCEPT_RC"; }
        echo "Accepted /Volumes/Builds/tart as this node's tart store"
        ;;
    "local up")
        cp "$config" "$BILLET_FAKE_STATE/at-up" 2>/dev/null || :
        [ "${BILLET_FAKE_UP_RC:-0}" = 0 ] || { echo "refuse   the loaded sh.billet.node differs from its plist" >&2; exit "$BILLET_FAKE_UP_RC"; }
        if [ -f "$BILLET_FAKE_STATE/running" ] || [ -n "${BILLET_FAKE_RESTARTED:-}" ]; then
            echo "start    sh.billet.node is already running; left alone (a restart is a drain)"
            echo "enable   sh.billet.node is already enabled"
        else
            : >"$BILLET_FAKE_STATE/running"
            echo "start    sh.billet.node"
            echo "         the same pid survived a settle window"
            echo "enable   sh.billet.node (in the gui domain)"
        fi
        echo "schedule sh.billet.upgrade is installed and loaded"
        ;;
esac
exit 0
EOF
chmod +x "$work/bin/billet"

# THE FAKE ls answers only the role's `ls -lde`: a listing, with an access
# control entry under the macOS format when the case asks for one.
cat >"$work/bin/ls" <<'EOF'
#!/bin/sh
[ "${BILLET_FAKE_LS_RC:-0}" = 0 ] || { echo "ls: cannot read" >&2; exit "$BILLET_FAKE_LS_RC"; }
shift
for p in "$@"; do
    echo "-rw-------  1 node  staff  64 Sep 28 04:21 $p"
    [ -n "${BILLET_FAKE_ACL:-}" ] && echo " 0: group:everyone allow write"
done
exit 0
EOF
chmod +x "$work/bin/ls"

cat >"$work/play.yml" <<'EOF'
- name: macos node
  hosts: all
  connection: local
  gather_facts: false
  vars:
    billet_macos_node_platform: "{{ lookup('env', 'BILLET_TEST_PLATFORM') | default('Darwin', true) }}"
    billet_macos_node_config_path: "{{ lookup('env', 'BILLET_TEST_ROOT') }}/etc/billet/billet.yaml"
    billet_macos_node_binary: "{{ lookup('env', 'BILLET_TEST_BINARY') }}"
    billet_macos_node_path: "{{ lookup('env', 'BILLET_TEST_BIN') }}:/usr/bin:/bin"
    billet_macos_node_poll: 1
    # /proc is a device of its own on Linux, so the gate's stores are made
    # unless a case names its own boot volume.
    billet_macos_node_boot_volumes: "{{ (lookup('env', 'BILLET_TEST_BOOT_VOLUMES') | default('/proc', true)).split(',') }}"
  roles:
    - role: billet_dev.billet.macos_node
EOF

cat >"$work/config-a.yml" <<'EOF'
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
EOF
cat >"$work/config-b.yml" <<'EOF'
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
    max_vcpu: 16
EOF
printf 'mac-1 ansible_host=127.0.0.1\n' >"$work/inventory.ini"
conf=$work/root/etc/billet/billet.yaml

# run <name> <expect> [ENV=value ...] -- [ansible-playbook args]
#
# The root and the fake's state persist between cases unless a case resets
# them, because the idempotence and the change cases converge the Mac a case
# earlier left behind.
run() {
    name=$1; expect=$2; shift 2
    envs=""
    while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do envs="$envs $1"; shift; done
    [ "$#" -gt 0 ] && shift
    : >"$work/calls"
    rm -f "$work/state/checked" "$work/state/at-down" "$work/state/at-up" "$work/state/store-at-check" "$work/state/at-accept"
    status=0
    # shellcheck disable=SC2086
    env BILLET_FAKE_CALLS="$work/calls" BILLET_FAKE_STATE="$work/state" BILLET_FAKE_FIXTURES="$here/fixtures" \
        BILLET_TEST_ROOT="$work/root" BILLET_TEST_BIN="$work/bin" BILLET_TEST_BINARY="$work/bin/billet" \
        ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections" \
        ANSIBLE_STDOUT_CALLBACK=default ANSIBLE_FORCE_COLOR=0 ANSIBLE_NOCOLOR=1 \
        $envs \
        ansible-playbook -i "$work/inventory.ini" --diff -v "$@" "$work/play.yml" \
        >"$work/out.log" 2>&1 || status=$?
    judge "$name" "$status" "$work/out.log" "$expect" "${BILLET_TEST_STAGED:-}"
    BILLET_TEST_STAGED=
}

# A SET-UP MAC: billet installed, a configuration the setup wrote, and a
# running node, which is what docs/deploying/mac-tart.md leaves behind.
fresh() {
    rm -rf "$work/root" "$work/state"
    mkdir -p "$work/root/etc/billet" "$work/state"
    chmod 0755 "$work/root/etc/billet"
    printf 'node:\n  name: mac-1\n  provider: tart\n' >"$conf"
    chmod 0600 "$conf"
    : >"$work/state/running"
}

calls_are() {
    got=$(sed -e 's/ --config .*//' -e 's/ --installed .*//' "$work/calls" | tr '\n' ';')
    [ "$got" = "$1" ] || { echo "FAIL: $2: billet was called as [$got], want [$1]" >&2; exit 1; }
}

no_candidate() {
    for f in "$work/root/etc/billet"/.billet.yaml.candidate*; do
        if [ -e "$f" ]; then echo "FAIL: $1: the candidate $f was left behind" >&2; exit 1; fi
    done
}

# is_config <file> <max_vcpu or none>: the file is, byte for byte, what
# the host role's billet.yaml.j2 renders for config-a (or config-b): the
# marker line, then to_nice_yaml(indent=2, sort_keys=false), key order and
# trailing newline included (measured with ansible-core's filter, 2026-09-28).
is_config() {
    printf '%s\n' '# Rendered by the billet_dev.billet collection from billet_config: change the inventory, not this file.' >"$work/want.yaml"
    printf 'node:\n  name: mac-1\n  server_addr: 10.0.0.1:7717\n  provider: tart\n' >>"$work/want.yaml"
    [ "$2" = none ] || printf '  max_vcpu: %s\n' "$2" >>"$work/want.yaml"
    cmp -s "$1" "$work/want.yaml" || { echo "FAIL: $1 is not the rendered billet_config: $(cat "$1")" >&2; exit 1; }
}

# 1. No billet_config: nothing asked of billet, nothing changed.
fresh
cp "$conf" "$work/before.yaml"
run "no billet_config does nothing" pass --
[ ! -s "$work/calls" ] || { echo "FAIL: a Mac with no billet_config called billet: $(cat "$work/calls")" >&2; exit 1; }
[ "$(recap_changed_of "$work/out.log")" = 0 ] || { echo "FAIL: a Mac with no billet_config changed something" >&2; exit 1; }
cmp -s "$conf" "$work/before.yaml" || { echo "FAIL: a Mac with no billet_config had its configuration changed" >&2; exit 1; }

# 2. A Mac whose configuration is missing: nothing can tell whether a node is
#    running from a file that was removed, so nothing is asked or written.
rm -f "$conf"
run "a missing configuration is refused" "cannot be told apart from a running node" -- -e "@$work/config-a.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a missing configuration reached billet: $(cat "$work/calls")" >&2; exit 1; }
[ ! -e "$conf" ] || { echo "FAIL: a missing configuration was written" >&2; exit 1; }

# 3. The inventory's configuration over the setup's: checked as a candidate,
#    drained against the setup's, installed 0600, brought up.
fresh
cp "$conf" "$work/old.yaml"
run "a changed configuration drains, replaces and brings up" pass -- -e "@$work/config-a.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "a changed configuration"
is_config "$conf" none
cmp -s "$work/state/checked" "$conf" || { echo "FAIL: the check was not given the configuration that was installed" >&2; exit 1; }
cmp -s "$work/state/at-down" "$work/old.yaml" || { echo "FAIL: the drain did not run against the configuration the node was running" >&2; exit 1; }
cmp -s "$work/state/at-up" "$conf" || { echo "FAIL: the node was brought up on another configuration" >&2; exit 1; }
[ "$(stat -c %a "$conf" 2>/dev/null || stat -f %Lp "$conf")" = 600 ] || { echo "FAIL: the configuration is not 0600" >&2; exit 1; }
kept=false
for f in "$work/root/etc/billet"/billet.yaml.*~; do
    if [ -f "$f" ] && cmp -s "$f" "$work/old.yaml"; then kept=true; fi
done
[ "$kept" = true ] || { echo "FAIL: the previous configuration was not kept" >&2; ls -la "$work/root/etc/billet" >&2; exit 1; }
no_candidate "a changed configuration"

# 4. The same configuration again: `local up` alone, and the run is changed=0.
run "an unchanged configuration only brings the node up" pass -- -e "@$work/config-a.yml"
calls_are "billet node tart-store accept --if-stopped;billet local up;" "an unchanged configuration"
[ "$(recap_changed_of "$work/out.log")" = 0 ] || { echo "FAIL: an unchanged configuration was not changed=0" >&2; sed -n '/PLAY RECAP/,$p' "$work/out.log" >&2; exit 1; }

# 5. A candidate billet refuses: no drain, the configuration untouched.
cp "$conf" "$work/before.yaml"
run "a refused candidate drains nothing" "The node was not stopped" BILLET_FAKE_CHECK_RC=1 -- -e "@$work/config-b.yml"
calls_are "billet check;" "a refused candidate"
cmp -s "$conf" "$work/before.yaml" || { echo "FAIL: a refused candidate changed the configuration" >&2; exit 1; }
grep -q 'tart binary is not installed' "$work/out.log" || { echo "FAIL: the refusal did not quote the check" >&2; exit 1; }
no_candidate "a refused candidate"

# 6. A drain that fails: nothing replaced and nothing brought up.
run "a failed drain replaces nothing" "is unchanged" BILLET_FAKE_DOWN_RC=1 -- -e "@$work/config-b.yml"
calls_are "billet check;billet node config-change;billet local down;" "a failed drain"
cmp -s "$conf" "$work/before.yaml" || { echo "FAIL: a failed drain was followed by a replacement" >&2; exit 1; }
no_candidate "a failed drain"

# 7. A dry run of a change: the diff, and billet is never asked anything.
run "a dry run diffs and runs nothing" pass -- --check -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a dry run called billet: $(cat "$work/calls")" >&2; exit 1; }
cmp -s "$conf" "$work/before.yaml" || { echo "FAIL: a dry run changed the configuration" >&2; exit 1; }
grep -q '^+  max_vcpu: 16$' "$work/out.log" || { echo "FAIL: a dry run printed no diff" >&2; exit 1; }
grep -q 'runs `billet local down`' "$work/out.log" || { echo "FAIL: a dry run did not say a converge would drain" >&2; exit 1; }
grep -q 'billet node tart-store accept --if-stopped' "$work/out.log" || { echo "FAIL: a dry run did not say a converge would accept the store" >&2; exit 1; }

# 8. `local up` refusing after the replacement: the run fails, says where the
#    previous configuration is, and does not claim the node is stopped.
BILLET_TEST_STAGED=staged run "a node that does not come up is reported with the backup" "The previous configuration is at" \
    BILLET_FAKE_UP_RC=1 -- -e "@$work/config-b.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "a node that did not come up"
grep -q 'differs from its plist' "$work/out.log" || { echo "FAIL: the refusal did not quote local up" >&2; exit 1; }
grep -q 'billet local status' "$work/out.log" || { echo "FAIL: the refusal did not name local status" >&2; exit 1; }
is_config "$conf" 16

# 9. Refusals before anything is asked of billet.
fresh
run "a host that is not a Mac is refused" "reports Linux" BILLET_TEST_PLATFORM=Linux -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a Linux host reached billet" >&2; exit 1; }

run "a Mac with no billet is refused" "never installs or moves billet" "BILLET_TEST_BINARY=$work/absent/billet" -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a Mac with no billet reached billet" >&2; exit 1; }

chmod 0775 "$work/root/etc/billet"
run "a configuration directory others can write is refused" "writable by its group or by others" -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a writable directory reached billet" >&2; exit 1; }
chmod 0755 "$work/root/etc/billet"

chmod 0620 "$conf"
run "a configuration others can write is refused" "writable by nobody else" -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a writable configuration reached billet" >&2; exit 1; }
chmod 0600 "$conf"

run "an access control entry is refused" "carries an access control entry" BILLET_FAKE_ACL=1 -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: a configuration with an ACL reached billet" >&2; exit 1; }
grep -q 'group:everyone allow write' "$work/out.log" || { echo "FAIL: the ACL refusal did not quote the entry" >&2; exit 1; }

run "an unreadable ACL listing is refused" "could not be listed" BILLET_FAKE_LS_RC=1 -- -e "@$work/config-b.yml"
[ ! -s "$work/calls" ] || { echo "FAIL: an unreadable ACL listing reached billet" >&2; exit 1; }

# 10. Something starting the node between the drain and the install: the
#     final `up` finds it running on the replaced configuration, and the run
#     must fail rather than report a converged node.
BILLET_TEST_STAGED=staged run "a node restarted during the converge is refused" "something started it between the drain and the install" \
    BILLET_FAKE_RESTARTED=1 -- -e "@$work/config-b.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "a node restarted during the converge"

# 11. A change billet says the node does not read (#183: a tier or a nodes:
#     entry for another host in a shared catalogue): checked, installed, and
#     the node is NOT drained; `local up` finds it running and leaves it be.
fresh
cp "$conf" "$work/old.yaml"
run "a change the node does not read is installed without a drain" pass BILLET_FAKE_VERDICT=keep -- -e "@$work/config-a.yml"
calls_are "billet check;billet node config-change;billet node tart-store accept --if-stopped;billet local up;" "a change the node does not read"
is_config "$conf" none
[ ! -e "$work/state/at-down" ] || { echo "FAIL: a change the node does not read drained it" >&2; exit 1; }
grep -q 'billet node config-change --installed '"$conf"' --candidate '"$work/root/etc/billet/.billet.yaml.candidate." "$work/calls" ||
    { echo "FAIL: the verdict was not asked about the installed file and this run's candidate: $(cat "$work/calls")" >&2; exit 1; }
no_candidate "a change the node does not read"

# 12. A billet without the verb (a release before it): no verdict is a drain,
#     exactly as before.
fresh
run "no verdict is a drain" pass BILLET_FAKE_VERDICT=absent -- -e "@$work/config-a.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "no verdict"
is_config "$conf" none
no_candidate "no verdict"

# 13. An answer that is not billet's keep (half of one, none at all, or keep
#     from a call that failed) is a drain, and never a failed converge.
for verdict in truncated empty failed-keep; do
    fresh
    run "a $verdict answer is a drain" pass BILLET_FAKE_VERDICT=$verdict -- -e "@$work/config-a.yml"
    calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "a $verdict answer"
    is_config "$conf" none
    no_candidate "a $verdict answer"
done

# 14. A configuration naming a tart store (#1460): its directory is made as the
#     node account, 0700, before the candidate is checked, since the check
#     proves the volume it is on; nothing else of the drive is touched.
store="$work/root/Volumes/Builds/tart"
cat >"$work/config-c.yml" <<EOF
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
    tart:
      storage_dir: $store
EOF
fresh
mkdir -p "$(dirname "$store")"   # the drive, mounted
run "a configured tart store's directory is made before the check" pass BILLET_FAKE_STORE="$store" -- -e "@$work/config-c.yml"
[ -d "$store" ] || { echo "FAIL: the configured tart store's directory was not made" >&2; exit 1; }
[ "$(stat -c %a "$store" 2>/dev/null || stat -f %Lp "$store")" = 700 ] || { echo "FAIL: the store's directory is not 0700" >&2; exit 1; }
[ -e "$work/state/store-at-check" ] || { echo "FAIL: the store's directory was not there when the candidate was checked" >&2; exit 1; }
no_candidate "a configured tart store"
cmp -s "$work/state/at-accept" "$conf" || { echo "FAIL: the store was accepted before the new configuration was installed" >&2; exit 1; }

# 14b. A store the node cannot be proved to have left: the accept refuses, and
#      the node is left stopped rather than started on a store it would refuse.
fresh
mkdir -p "$store"
BILLET_TEST_STAGED=staged run "a store not proved left keeps the node stopped" "Refuse to start a node on a tart store not proved left" BILLET_FAKE_STORE="$store" BILLET_FAKE_ACCEPT_RC=1 -- -e "@$work/config-c.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;" "a store not proved left"

# 14c. The converge after it, the configuration already installed and the
#      node stopped: the accept is asked again, and once it is proved the node
#      starts.
run "a converge after a refused accept accepts and starts" pass BILLET_FAKE_STORE="$store" -- -e "@$work/config-c.yml"
calls_are "billet node tart-store accept --if-stopped;billet local up;" "a converge after a refused accept"

# 14e. A genuine refusal that mentions the older billet's words is a refusal:
#      only the older billet's exact line, with its status, is nothing to accept.
fresh
mkdir -p "$store"
BILLET_TEST_STAGED=staged run "a refusal naming the older words still refuses" "Refuse to start a node on a tart store not proved left" BILLET_FAKE_STORE="$store" BILLET_FAKE_ACCEPT_NAMING=1 -- -e "@$work/config-c.yml"

# 14d. An installed billet from before the accept: its refusal of the word is
#      nothing to accept, and the node starts.
fresh
run "an older billet's refusal of the accept is nothing to accept" pass BILLET_FAKE_ACCEPT_OLD=1 -- -e "@$work/config-b.yml"
calls_are "billet check;billet node config-change;billet local down;billet node tart-store accept --if-stopped;billet local up;" "an older billet"

# 15. A configured tart store whose drive is not mounted: its mount point is not
#     there, so nothing is made in its place and the converge fails before the
#     node is drained; an existing directory is never chmod'ed.
gone="$work/root/Volumes/Gone/tart"
sed "s#$store#$gone#" "$work/config-c.yml" >"$work/config-d.yml"
fresh
run "a store whose drive is not mounted is refused" "Refuse a tart store whose drive is not mounted" -- -e "@$work/config-d.yml"
[ ! -e "$work/root/Volumes/Gone" ] || { echo "FAIL: a missing drive's mount point was made" >&2; exit 1; }
[ ! -e "$work/state/at-down" ] || { echo "FAIL: a store whose drive is not mounted drained the node" >&2; exit 1; }
fresh
mkdir -p "$store"
chmod 0755 "$store"
run "an existing store's directory is left as it is" pass BILLET_FAKE_STORE="$store" -- -e "@$work/config-c.yml"
[ "$(stat -c %a "$store" 2>/dev/null || stat -f %Lp "$store")" = 755 ] || { echo "FAIL: an existing store's directory was chmod'ed" >&2; exit 1; }

# 16. A drive's mount point left behind, empty, on the boot volume: the parent
#     is there but on a boot volume's device, so nothing is made in it.
left="$work/root/Volumes/Left/tart"
sed "s#$store#$left#" "$work/config-c.yml" >"$work/config-e.yml"
fresh
mkdir -p "$(dirname "$left")"
run "a store under a mount point left on the boot volume is refused" "Refuse a tart store whose drive is not mounted" BILLET_TEST_BOOT_VOLUMES="$work/root" -- -e "@$work/config-e.yml"
[ ! -e "$left" ] || { echo "FAIL: a store was made under a mount point left on the boot volume" >&2; exit 1; }
[ ! -e "$work/state/at-down" ] || { echo "FAIL: a store on the boot volume drained the node" >&2; exit 1; }

# 16b. A boot volume the role cannot read: whether the parent is on it cannot
#      be told, so nothing is made.
fresh
mkdir -p "$(dirname "$store")"
run "a boot volume that cannot be read makes nothing" "Refuse a boot volume the role cannot read" BILLET_TEST_BOOT_VOLUMES="/nonexistent-boot-volume" -- -e "@$work/config-c.yml"
[ ! -e "$store" ] || { echo "FAIL: a store was made beside a boot volume that could not be read" >&2; exit 1; }

# 16c. A store path holding a $: stat would expand it and mkdir would not, so
#      it is refused before anything is looked at or made.
dollar="$work/root/Volumes/\$USER/tart"
cat >"$work/config-h.yml" <<EOF
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
    tart:
      storage_dir: '$dollar'
EOF
fresh
mkdir -p "$work/root/Volumes/\$USER"
run "a store path holding a dollar is refused" "Refuse a tart store path the role cannot read literally" -- -e "@$work/config-h.yml"
[ ! -e "$dollar" ] || { echo "FAIL: a store path holding a dollar was made" >&2; exit 1; }

# 17. A store's path is read literally: a [ in it is no glob, so another
#     directory its pattern would match does not stand in for it.
literal="$work/root/Volumes/Builds[1]/tart"
cat >"$work/config-f.yml" <<EOF
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
    tart:
      storage_dir: "$literal"
EOF
fresh
mkdir -p "$(dirname "$literal")" "$work/root/Volumes/Builds1/tart"
run "a store's path is read literally" pass BILLET_FAKE_STORE="$literal" -- -e "@$work/config-f.yml"
[ -d "$literal" ] || { echo "FAIL: a store whose path a glob would match elsewhere was not made" >&2; exit 1; }

# 18. A setting of blanks names no store, as billet reads it: nothing is made.
cat >"$work/config-g.yml" <<EOF
billet_config:
  node:
    name: mac-1
    server_addr: 10.0.0.1:7717
    provider: tart
    tart:
      storage_dir: "   "
EOF
fresh
run "a blank store setting makes nothing" pass -- -e "@$work/config-g.yml"
[ -z "$(find "$work/root" -name '*   *' -print -quit)" ] || { echo "FAIL: a blank store setting made a directory" >&2; exit 1; }

echo "macos-node-check: every case behaved as the role requires"
