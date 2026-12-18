#!/bin/sh
# A host that runs the browser gateway alone (#2200), converged for real by the
# browser_gateway role on this machine's systemd, with billet built from this
# checkout (or the one CI built, BILLET_GATEWAY_CHECK_BINARY):
#
#   1. inputs it cannot run on, a file without nodes among them, are refused before
#      anything is written;
#   2. a fresh host's gateway is installed and serves the file written, holding
#      nothing, and the same converge again changes nothing;
#   3. a node added is a reload the gateway says it took, under a session it holds,
#      and the same converge again is nothing;
#   4. a file the gateway would not take is refused before it is written;
#   5. with a session held, a change that restarts it is refused, its file and its
#      billet left as they were: a resolver changed, billet replaced, and a billet an
#      interrupted converge replaced before the restart it owed;
#   6. with billet_browser_upgrade_may_end_sessions it is restarted onto its file.
#
# IT MAKES AN ACCOUNT, UNITS AND AN INTERFACE AS ROOT, AND REMOVES THEM, so it runs
# only where BILLET_GATEWAY_CHECK_THROWAWAY=1 says the machine is a throwaway one
# (CI's runner), and refuses one holding anything of billet's gateway already.
set -eu

die() {
	echo "browser-gateway-check: $*" >&2
	exit 1
}

[ "${BILLET_GATEWAY_CHECK_THROWAWAY:-}" = 1 ] ||
	die "this makes and removes the gateway's account, units and state as root; run it on a throwaway machine, with BILLET_GATEWAY_CHECK_THROWAWAY=1"

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
repo_root=$(CDPATH= cd -- "$here/../../../.." && pwd)
export ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections"

# as_root CMD...: CMD as root, through sudo where this account is not.
as_root() {
	if [ "$(id -u)" -eq 0 ]; then "$@"; else sudo -n "$@"; fi
}

address=192.0.2.10
link=billetgwcheck

# NOTHING IT WOULD REMOVE MAY BE THERE BEFORE IT, a link included.
for path in /usr/bin/billet /usr/bin/.billet-gateway-check /etc/systemd/system/billet-gateway.service /etc/systemd/system/billet-gateway.socket \
	/etc/systemd/system/billet-gateway.service.d /etc/billet-gateway /var/lib/billet-gateway \
	/var/cache/billet-provision/billet-gateway-candidate; do
	if as_root test -e "$path" || as_root test -L "$path"; then
		die "$path is here already; run this on a machine with nothing of billet's gateway"
	fi
done
if getent passwd billet-gateway >/dev/null || getent group billet-gateway >/dev/null || ip link show "$link" >/dev/null 2>&1; then
	die "the gateway's account or group, or the interface $link, is here already"
fi

work=$(mktemp -d)
made_link=false

cleanup() {
	as_root systemctl disable --now billet-gateway.service billet-gateway.socket >/dev/null 2>&1 || true
	as_root rm -rf /etc/systemd/system/billet-gateway.service /etc/systemd/system/billet-gateway.socket \
		/etc/systemd/system/billet-gateway.service.d /etc/billet-gateway /var/lib/billet-gateway \
		/usr/bin/billet /usr/bin/.billet-gateway-check /var/cache/billet-provision/billet-gateway-candidate
	as_root systemctl daemon-reload || true
	as_root userdel billet-gateway >/dev/null 2>&1 || true
	as_root groupdel billet-gateway >/dev/null 2>&1 || true
	if [ "$made_link" = true ]; then as_root ip link del "$link" || true; fi
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

binary=${BILLET_GATEWAY_CHECK_BINARY:-}
if [ -z "$binary" ]; then
	(cd "$repo_root" && CGO_ENABLED=0 go build -o "$work/billet" ./cmd/billet)
	binary=$work/billet
fi
# ANOTHER BILLET, the same program with a byte more, which runs as it does.
cp "$binary" "$work/other"
printf '\n' >>"$work/other"

# THE GATEWAY'S ADDRESS, on an interface of the run's own: never loopback, which
# its unit denies, and never the machine's own.
as_root ip link add "$link" type dummy
made_link=true
as_root ip addr add "$address/32" dev "$link"
as_root ip link set "$link" up

# converge NAME [ARG...]: the role, its log NAME's and its status in NAME.status.
converge() {
	name=$1
	shift
	status=0
	ansible-playbook -i localhost, --connection=local \
		-e "billet_gateway_check_binary=$binary" -e "billet_gateway_check_address=$address" "$@" \
		"$here/browser-gateway-converge.yml" >"$work/$name.log" 2>&1 || status=$?
	echo "$status" >"$work/$name.status"
}

# must NAME: the converge must have succeeded.
must() {
	if [ "$(cat "$work/$1.status")" -ne 0 ]; then
		cat "$work/$1.log"
		die "the $1 converge failed"
	fi
}

# refused NAME TASK: the converge must have failed, at TASK: the last task heading
# before its first failure, however many lines Ansible writes between them.
refused() {
	failed_at=$(awk '/^TASK \[/ { task = $0 } /^fatal: \[localhost\]: FAILED!/ { print task; exit }' "$work/$1.log")
	if [ "$(cat "$work/$1.status")" -eq 0 ] ||
		[ "${failed_at%%\]*}" != "TASK [billet_dev.billet.browser_gateway : $2" ]; then
		cat "$work/$1.log"
		die "the $1 converge was not refused at '$2'"
	fi
}

# THE RECAP'S changed= COUNT, from the recap row alone.
changed() {
	sed -n '/^PLAY RECAP/,$p' "$work/$1.log" | sed -n 's/^localhost *: .*changed=\([0-9][0-9]*\).*failed=0 .*/\1/p'
}

# THE SERVICE'S INVOCATION, which every start and restart makes anew and a reload keeps.
invocation() {
	as_root systemctl show billet-gateway.service --property=InvocationID --value
}

# held WANT: the gateway must say it holds WANT sessions, its command succeeding.
held() {
	says=$(as_root /usr/bin/billet gateway held) || die "billet gateway held failed: $says"
	[ "$says" = "held $1" ] || die "the gateway says '$says', want held $1"
}

# applied: the gateway's word of the file it runs; wanted: the installed file's.
applied() {
	as_root /usr/bin/billet gateway applied
}
wanted() {
	as_root /usr/bin/billet gateway check --config /etc/billet-gateway/gateway.yaml --digests
}

# took: the gateway runs the installed file, by its own word.
took() {
	[ "$(applied)" = "$(wanted)" ] || die "the gateway runs $(applied), not its file's $(wanted)"
}

register() {
	as_root python3 -c '
import json, socket, sys
s = socket.socket(socket.AF_UNIX)
s.connect("/run/billet-gateway/control.sock")
s.sendall((json.dumps({"op": "register", "digest": sys.argv[1] * 64, "open": True}) + "\n").encode())
assert s.recv(4096).strip() == b"{}", "the registration was refused"
' "$1"
}

file_sum() {
	as_root sha256sum /etc/billet-gateway/gateway.yaml | cut -d' ' -f1
}

billet_sum() {
	as_root sha256sum /usr/bin/billet | cut -d' ' -f1
}

key_a=$(printf 'a%.0s' $(seq 64))
key_b=$(printf 'b%.0s' $(seq 64))
one="{\"name\": \"n1\", \"keys\": [\"$key_a\"]}"
two="$one, {\"name\": \"n2\", \"keys\": [\"$key_b\"]}"

# 1. INPUTS IT CANNOT RUN ON ARE REFUSED BEFORE ANYTHING IS WRITTEN.
converge noaddresses -e '{"billet_gateway_check_host_addresses": []}'
refused noaddresses "Refuse a browser gateway host's inputs that cannot run its gateway"
converge nonodes -e '{"billet_gateway_check_no_nodes": true}'
refused nonodes "Refuse a browser gateway host's inputs that cannot run its gateway"
[ ! -e /usr/bin/billet ] && ! getent passwd billet-gateway >/dev/null ||
	die "a refused converge wrote billet or made the gateway's account"

# 2. A FRESH HOST'S GATEWAY SERVES ITS FILE, HOLDING NOTHING; THE SAME AGAIN IS NOTHING.
converge fresh
must fresh
[ "$(as_root systemctl is-active billet-gateway.service)" = active ] || die "the gateway does not serve after a fresh converge"
held 0
took
[ "$(changed fresh)" -gt 0 ] || die "a fresh converge changed nothing"
first=$(invocation)

converge again
must again
[ "$(changed again)" = 0 ] || { cat "$work/again.log"; die "the same converge again changed $(changed again)"; }
[ "$(invocation)" = "$first" ] || die "the same converge again restarted the gateway"

# 3. A NODE ADDED, UNDER A SESSION HELD, IS A RELOAD THE GATEWAY SAYS IT TOOK.
register c
held 1
before=$(applied)
converge node -e "{\"billet_gateway_check_nodes\": [$one]}"
must node
[ "$(invocation)" = "$first" ] || die "a node added restarted the gateway"
took
[ "$(applied)" != "$before" ] || die "a node added left the gateway on the file it ran"
held 1

converge nodeagain -e "{\"billet_gateway_check_nodes\": [$one]}"
must nodeagain
[ "$(changed nodeagain)" = 0 ] || die "the same node again changed $(changed nodeagain)"
[ "$(invocation)" = "$first" ] || die "the same node again restarted the gateway"

converge nodes -e "{\"billet_gateway_check_nodes\": [$two]}"
must nodes
[ "$(invocation)" = "$first" ] || die "a second node added restarted the gateway"
took
held 1

# 4. A FILE THE GATEWAY WOULD NOT TAKE IS REFUSED BEFORE IT IS WRITTEN.
sum=$(file_sum)
converge private -e "{\"billet_gateway_check_nodes\": [$two], \"billet_gateway_check_resolvers\": [\"10.0.0.2:53\"]}"
refused private "Refuse a file the gateway would not take"
[ "$(file_sum)" = "$sum" ] || die "a file the gateway would not take was written"
[ "$(invocation)" = "$first" ] || die "a file the gateway would not take restarted it"

# 5. WITH A SESSION HELD, WHAT RESTARTS THE GATEWAY IS REFUSED, AND CHANGES NOTHING.
converge resolvers -e "{\"billet_gateway_check_nodes\": [$two], \"billet_gateway_check_resolvers\": [\"1.1.1.1:53\"]}"
refused resolvers "Refuse to end the sessions the browser gateway holds"
grep -q "the gateway says held 1" "$work/resolvers.log" || die "the refusal did not say what the gateway holds"
[ "$(file_sum)" = "$sum" ] || die "a refused converge changed the gateway's file"
[ "$(invocation)" = "$first" ] || die "a refused converge restarted the gateway"

bsum=$(billet_sum)
converge replaced -e "billet_gateway_check_binary=$work/other" -e "{\"billet_gateway_check_nodes\": [$two]}"
refused replaced "Refuse to end the sessions the browser gateway holds"
grep -q "replaces billet on" "$work/replaced.log" || die "the refusal did not say it replaces billet"
[ "$(billet_sum)" = "$bsum" ] || die "a refused converge replaced billet"
[ "$(invocation)" = "$first" ] || die "a refused converge restarted the gateway"

# A BILLET AN INTERRUPTED CONVERGE REPLACED, ITS RESTART STILL OWED: nothing this
# converge changes, and the restart it would make is refused all the same.
as_root cp "$work/other" /usr/bin/.billet-gateway-check
as_root mv /usr/bin/.billet-gateway-check /usr/bin/billet
converge pending -e "billet_gateway_check_binary=$work/other" -e "{\"billet_gateway_check_nodes\": [$two]}"
refused pending "Refuse to end the sessions the browser gateway holds"
[ "$(invocation)" = "$first" ] || die "a converge owing an interrupted converge's restart restarted the gateway"

# 6. TOLD TO END THEM, IT RESTARTS ONTO ITS FILE.
converge ended -e "billet_gateway_check_binary=$work/other" \
	-e "{\"billet_gateway_check_nodes\": [$two], \"billet_gateway_check_resolvers\": [\"1.1.1.1:53\"], \"billet_browser_upgrade_may_end_sessions\": true}"
must ended
[ "$(invocation)" != "$first" ] || die "a converge told to end the sessions did not restart the gateway"
held 0
took

echo "browser-gateway-check: refused before writing, served its file fresh, unchanged again, reloaded for nodes under a session, refused a file it would not take, refused to end a session three ways, restarted when told to"
