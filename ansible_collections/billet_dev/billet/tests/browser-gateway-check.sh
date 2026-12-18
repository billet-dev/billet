#!/bin/sh
# A host that runs the browser gateway alone (#2200), converged for real by the
# browser_gateway role on this machine's systemd, with billet built from this
# checkout (or the one CI built, BILLET_GATEWAY_CHECK_BINARY):
#
#   1. inputs it cannot run on are refused before anything is written;
#   2. a fresh host's gateway is installed and serves, holding no session;
#   3. the same converge again changes nothing and leaves it running;
#   4. a node added is a reload, never a restart;
#   5. a configuration it cannot tell the gateway read owes a restart, made while
#      it holds nothing;
#   6. with a session held, a change that restarts it is refused, its file left as
#      it was, and with billet_browser_upgrade_may_end_sessions it is restarted.
#
# IT MAKES AN ACCOUNT, UNITS AND AN INTERFACE AS ROOT, so it runs only on a
# throwaway machine (CI's runner): one where billet, the gateway's account or its
# unit is already there is refused, and everything it made is removed at its end.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
repo_root=$(CDPATH= cd -- "$here/../../../.." && pwd)
export ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections"

# as_root CMD...: CMD as root, through sudo where this account is not.
as_root() {
	if [ "$(id -u)" -eq 0 ]; then "$@"; else sudo -n "$@"; fi
}

die() {
	echo "browser-gateway-check: $*" >&2
	exit 1
}

if [ -e /usr/bin/billet ] || getent passwd billet-gateway >/dev/null ||
	[ -e /etc/systemd/system/billet-gateway.service ] || [ -e /etc/billet-gateway ]; then
	die "this machine has billet or its gateway already; run this on a throwaway machine"
fi

address=192.0.2.10
link=billetgwcheck
work=$(mktemp -d)
made_link=false

cleanup() {
	as_root systemctl disable --now billet-gateway.service billet-gateway.socket >/dev/null 2>&1 || true
	as_root rm -rf /etc/systemd/system/billet-gateway.service /etc/systemd/system/billet-gateway.socket \
		/etc/systemd/system/billet-gateway.service.d /etc/billet-gateway /var/lib/billet-gateway \
		/usr/bin/billet /var/cache/billet-provision/billet-gateway-candidate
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

started() {
	as_root systemctl show billet-gateway.service --property=ActiveEnterTimestamp --value
}

held() {
	as_root /usr/bin/billet gateway held 2>&1 || true
}

nodes() {
	printf '{"billet_gateway_check_nodes": [%s]%s}' "$1" "${2:-}"
}

key_a=$(printf 'a%.0s' $(seq 64))
key_b=$(printf 'b%.0s' $(seq 64))

# 1. INPUTS IT CANNOT RUN ON ARE REFUSED BEFORE ANYTHING IS WRITTEN.
converge noaddresses -e '{"billet_gateway_check_host_addresses": []}'
refused noaddresses "Refuse a browser gateway host's inputs that cannot run its gateway"
[ ! -e /usr/bin/billet ] && ! getent passwd billet-gateway >/dev/null ||
	die "a refused converge wrote billet or made the gateway's account"

# 2. A FRESH HOST'S GATEWAY SERVES, HOLDING NOTHING.
converge fresh
must fresh
[ "$(as_root systemctl is-active billet-gateway.service)" = active ] || die "the gateway does not serve after a fresh converge"
[ "$(held)" = "held 0" ] || die "a fresh gateway says '$(held)'"
[ "$(changed fresh)" -gt 0 ] || die "a fresh converge changed nothing"
first=$(started)

# 3. THE SAME AGAIN CHANGES NOTHING.
converge again
must again
[ "$(changed again)" = 0 ] || die "the same converge again changed $(changed again)"
[ "$(started)" = "$first" ] || die "the same converge again restarted the gateway"

# 4. A NODE ADDED IS A RELOAD.
converge node -e "$(nodes "{\"name\": \"n1\", \"keys\": [\"$key_a\"]}")"
must node
[ "$(started)" = "$first" ] || die "a node added restarted the gateway"
as_root journalctl -u billet-gateway.service --no-pager | grep -q "reload read its file, and admits its nodes nodes=1" ||
	die "a node added was not reloaded onto"

# 5. A FILE IT CANNOT TELL THE GATEWAY READ OWES A RESTART, made while it holds nothing.
as_root rm /etc/billet-gateway/converged.yaml
sleep 1
as_root touch /etc/billet-gateway/gateway.yaml
converge unknown -e "$(nodes "{\"name\": \"n1\", \"keys\": [\"$key_a\"]}")"
must unknown
second=$(started)
[ "$second" != "$first" ] || die "a file the gateway may not have read did not restart it"

# 6. A SESSION HELD: a restart is refused, its file left as it was, and made with the flag.
as_root python3 -c '
import json, socket
s = socket.socket(socket.AF_UNIX)
s.connect("/run/billet-gateway/control.sock")
s.sendall((json.dumps({"op": "register", "digest": "c" * 64, "open": True}) + "\n").encode())
assert s.recv(4096).strip() == b"{}", "the registration was refused"
'
[ "$(held)" = "held 1" ] || die "a gateway holding a session says '$(held)'"
before=$(as_root sha256sum /etc/billet-gateway/gateway.yaml)
converge resolvers -e "$(nodes "{\"name\": \"n1\", \"keys\": [\"$key_a\"]}" ', "billet_gateway_check_resolvers": ["1.1.1.1:53"]')"
refused resolvers "Refuse to end the sessions the browser gateway holds"
grep -q "the gateway says held 1" "$work/resolvers.log" || die "the refusal did not say what the gateway holds"
[ "$(as_root sha256sum /etc/billet-gateway/gateway.yaml)" = "$before" ] || die "a refused converge changed the gateway's file"
[ "$(started)" = "$second" ] || die "a refused converge restarted the gateway"

converge ended -e "$(nodes "{\"name\": \"n1\", \"keys\": [\"$key_a\"]}, {\"name\": \"n2\", \"keys\": [\"$key_b\"]}" ', "billet_gateway_check_resolvers": ["1.1.1.1:53"], "billet_browser_upgrade_may_end_sessions": true')"
must ended
[ "$(started)" != "$second" ] || die "a converge told to end the sessions did not restart the gateway"
[ "$(held)" = "held 0" ] || die "a restarted gateway says '$(held)'"

echo "browser-gateway-check: refused before writing, served fresh, unchanged again, reloaded for a node, restarted on a file it could not tell, refused under a session and restarted with the flag"
