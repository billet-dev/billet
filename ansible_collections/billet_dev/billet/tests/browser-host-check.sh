#!/bin/sh
# A browser-only host (#2238): browser-host-check.yml, then the image billet's
# install run for real three times into a directory of this run's, each run's
# recap read: the first installs, the second changes nothing, and a third from
# another file replaces it.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
export ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections"

binary=""
for candidate in /usr/bin/true /bin/true; do
	if [ -f "$candidate" ]; then binary=$candidate; break; fi
done
if [ -z "$binary" ]; then
	echo "browser-host-check: no no-op binary for the role" >&2
	exit 1
fi


# as_root CMD...: CMD as root, through sudo where this account is not.
as_root() {
	if [ "$(id -u)" -eq 0 ]; then "$@"; else sudo -n "$@"; fi
}

# /opt AS A HOST HOLDS IT, root's and written by no one else, as the role requires of
# every directory on the way to the image's billet. GitHub's runner image leaves it
# 0777, which the role rightly refuses, so for this run alone it loses group and
# other write, and gets its mode back at the end; where it is already right this
# changes nothing.
opt_mode=$(stat -c %a /opt)
case "$opt_mode" in
*[2367]? | *[2367]) as_root chmod go-w /opt ;;
esac

work=$(mktemp -d)
# THE IMAGE BILLET'S INSTALLS GO UNDER A DIRECTORY OF ROOT'S, as the role holds
# every directory on the way to be (root's, writable by no one else), so not under
# /tmp: a root-owned 0700 directory of this run's under /opt.
installs=$(as_root mktemp -d /opt/billet-browser-check.XXXXXX)
# THE INSTALL RUNS AS ROOT (become), so what it wrote is root's: the cleanup asks
# sudo for what this account cannot remove, so no root file is left behind.
# ONCE, ON EXIT: a signal exits, and the exit cleans up. A loop device is let go by
# the file it is over, the run's own, as losetup names it then: never by a number
# another process may have taken since, and whether or not losetup lived to say
# which number it attached. One that could not be listed or let go keeps its file,
# and fails the run.
# A second signal is ignored while it runs, so it runs to its end.
ledger_made=""
cleanup() {
	status=$?
	trap '' HUP INT TERM
	held=""
	if [ -n "$ledger_made" ]; then
		if devs=$(as_root losetup --associated "$installs/ledger.img" --noheadings --output NAME); then
			for dev in $devs; do
				as_root losetup -d "$dev" || held=1
			done
		else
			held=1
		fi
	fi
	rm -rf "$work" 2>/dev/null || as_root rm -rf "$work"
	if [ -n "$held" ]; then
		echo "browser-host-check: a loop device over $installs/ledger.img may still be attached; the file is kept" >&2
		status=1
	else
		as_root rm -rf "$installs"
	fi
	[ "$(stat -c %a /opt)" = "$opt_mode" ] || as_root chmod "$opt_mode" /opt
	exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# THE STATE VOLUME THE MODULE ALWAYS NAMES, as a blank loop device of the run's own
# (#2299): the dry runs inspect it and write nothing to it.
ledger_made=1
as_root truncate -s 64M "$installs/ledger.img"
ledger=$(as_root losetup --find --show "$installs/ledger.img")

for play in converge converge-remote check; do
	mode=""
	case "$play" in converge*) mode=--check ;; esac
	ansible-playbook $mode -i localhost, --connection=local \
		-e "billet_browser_check_binary_src=$binary" -e "billet_browser_check_ledger_device=$ledger" \
		"$here/browser-host-$play.yml" >"$work/$play.log" 2>&1 ||
		{ cat "$work/$play.log"; exit 1; }
	cat "$work/$play.log"
done

# task_answers PLAY TASK: what the run answered TASK with, its lines from its heading
# to the next heading.
task_answers() {
	awk -v want="TASK [billet_dev.billet.host : $2]" 'index($0, want) == 1 { on = 1; next } on && /^TASK \[/ { exit } on { print }' "$work/$1.log"
}

# A NODE WHOSE GATEWAY IS ON A HOST OF ITS OWN (#2200) RENDERS NO GATEWAY HERE: each
# of the gateway's tasks was skipped, where the node's own gateway ran them.
for task in "Render the browser gateway's configuration" "Install the browser gateway's units" "Decide the browser gateway's restart from what the host shows"; do
	task_answers converge "$task" | grep -q '^ok: \[localhost\]\|^changed: \[localhost\]' ||
		{ echo "browser-host-check: a node's own gateway did not run '$task'" >&2; exit 1; }
	answers=$(task_answers converge-remote "$task")
	[ -n "$answers" ] && ! printf '%s\n' "$answers" | grep -q '^ok: \|^changed: ' ||
		{ echo "browser-host-check: a node whose gateway is on another host ran '$task'" >&2; exit 1; }
done
echo "browser-host-check: a node whose gateway is on another host rendered none of it"

# THE RECAP'S changed= COUNT, from the recap row alone, its status kept apart.
changed() {
	sed -n '/^PLAY RECAP/,$p' "$1" | sed -n 's/^localhost *: .*changed=\([0-9][0-9]*\).*failed=0 .*/\1/p'
}

# install SOURCE NAME [DIR]: SOURCE is a local file, or release:VERSION for the
# release served from $work/releases; the run's log is NAME's, its status in
# $work/NAME.status.
install() {
	case "$1" in
	release:*) source="-e billet_browser_billet_version=${1#release:} -e billet_browser_billet_release_base=file://$work/releases" ;;
	*) source="-e billet_browser_billet_src=$1" ;;
	esac
	status=0
	# shellcheck disable=SC2086 # $source is two words of our own.
	ansible-playbook -i localhost, --connection=local $source -e "billet_browser_billet_dir=${3:-$installs/install}" \
		"$here/browser-host-billet.yml" >"$work/$2.log" 2>&1 || status=$?
	echo "$status" >"$work/$2.status"
}

# download_block NAME: the run's log from the download task's heading to the next task's.
download_block() {
	awk '/^TASK \[billet_dev\.billet\.host : Download the release.s linux\/amd64 archive\]/ { on = 1; print; next }
		on && /^TASK \[/ { exit }
		on { print }' "$work/$1.log"
}

# download_failure NAME: the run failed, and at the download, as the task that failed.
download_failure() {
	[ "$(cat "$work/$1.status")" -ne 0 ] && download_block "$1" | grep -q '^fatal: \[localhost\]: FAILED!'
}

# must NAME: the run must have succeeded.
must() {
	if [ "$(cat "$work/$1.status")" -ne 0 ]; then
		cat "$work/$1.log"
		echo "browser-host-check: the image billet's install ($1) failed" >&2
		exit 1
	fi
}

cp "$binary" "$work/first"
printf 'another billet\n' >"$work/second"

# A LINK ON THE WAY IS REFUSED BEFORE ANYTHING IS WRITTEN, wherever it leads.
as_root mkdir -m 0755 "$installs/elsewhere"
as_root ln -s "$installs/elsewhere" "$installs/linked"
install "$work/first" linked "$installs/linked"
if [ "$(cat "$work/linked.status")" -eq 0 ] ||
	! grep -q "Refuse an image billet's directory another account could change" "$work/linked.log" ||
	[ -n "$(as_root find "$installs/elsewhere" -mindepth 1 -print -quit)" ]; then
	cat "$work/linked.log"
	echo "browser-host-check: an install through a link was not refused before it wrote" >&2
	exit 1
fi

install "$work/first" first
must first
install "$work/first" again
must again
install "$work/second" replaced
must replaced

first=$(changed "$work/first.log")
again=$(changed "$work/again.log")
replaced=$(changed "$work/replaced.log")
installed=$installs/install/linux-amd64/billet
want=$(sha256sum "$work/second" | cut -d' ' -f1)

fail=0
[ -n "$first" ] && [ "$first" -gt 0 ] || { echo "browser-host-check: the first install changed '$first'" >&2; fail=1; }
[ "$again" = 0 ] || { echo "browser-host-check: the same file again changed '$again', want 0" >&2; fail=1; }
[ -n "$replaced" ] && [ "$replaced" -gt 0 ] || { echo "browser-host-check: another file changed '$replaced'" >&2; fail=1; }
[ "$(as_root sha256sum "$installed" | cut -d' ' -f1)" = "$want" ] || { echo "browser-host-check: the installed billet is not the second file" >&2; fail=1; }
[ "$(as_root cat "$installed.release")" = "local:$want
$want" ] || { echo "browser-host-check: the record says '$(as_root cat "$installed.release")'" >&2; fail=1; }
[ "$(as_root stat -c %a "$installed")" = 755 ] || { echo "browser-host-check: the installed billet is mode $(stat -c %a "$installed")" >&2; fail=1; }
if [ "$fail" -ne 0 ]; then
	cat "$work/first.log" "$work/again.log" "$work/replaced.log"
	exit 1
fi
echo "browser-host-check: installed ($first changed), unchanged (0), replaced ($replaced changed)"

# A DAMAGED FILE IS INSTALLED AGAIN, its record naming bytes it no longer holds.
# The file is root's, as the install made it.
printf 'damaged\n' | as_root tee "$installed" >/dev/null
install "$work/second" repaired
must repaired
[ "$(as_root sha256sum "$installed" | cut -d' ' -f1)" = "$want" ] || { echo "browser-host-check: a damaged billet was not installed again" >&2; exit 1; }
[ "$(changed "$work/repaired.log")" -gt 0 ] || { echo "browser-host-check: a damaged billet changed nothing" >&2; exit 1; }

# FROM A RELEASE: a directory standing for the release base, holding v0.0.1's
# linux/amd64 archive and its checksums. Installed, then with the archive gone
# converged again (a pin that has not moved fetches nothing), then moved to a
# release the base does not hold (a moved pin fetches, and fails here).
mkdir -p "$work/releases/v0.0.1" "$work/archive"
printf 'billet v0.0.1 for linux/amd64\n' >"$work/archive/billet"
tar -czf "$work/releases/v0.0.1/billet_0.0.1_linux_amd64.tar.gz" -C "$work/archive" billet
(cd "$work/releases/v0.0.1" && sha256sum billet_0.0.1_linux_amd64.tar.gz >checksums.txt)

install release:v0.0.1 release "$installs/from-release"
must release
rm "$work/releases/v0.0.1/billet_0.0.1_linux_amd64.tar.gz"
install release:v0.0.1 unmoved "$installs/from-release"
must unmoved
install release:v0.0.2 moved "$installs/from-release"

# A RELEASE WHOSE ARCHIVE DOES NOT MATCH ITS CHECKSUMS INSTALLS NOTHING.
mkdir -p "$work/releases/v0.0.3"
printf 'billet v0.0.3, tampered\n' >"$work/archive/billet"
tar -czf "$work/releases/v0.0.3/billet_0.0.3_linux_amd64.tar.gz" -C "$work/archive" billet
printf '%064d  billet_0.0.3_linux_amd64.tar.gz\n' 0 >"$work/releases/v0.0.3/checksums.txt"
install release:v0.0.3 tampered "$installs/from-release"

# AND A RELEASE THAT IS THERE REPLACES IT, BINARY AND RECORD.
mkdir -p "$work/releases/v0.0.4"
printf 'billet v0.0.4 for linux/amd64\n' >"$work/archive/billet"
tar -czf "$work/releases/v0.0.4/billet_0.0.4_linux_amd64.tar.gz" -C "$work/archive" billet
(cd "$work/releases/v0.0.4" && sha256sum billet_0.0.4_linux_amd64.tar.gz >checksums.txt)

released=$installs/from-release/linux-amd64/billet
first_sum=$(printf 'billet v0.0.1 for linux/amd64\n' | sha256sum | cut -d' ' -f1)
[ "$(as_root cat "$released")" = 'billet v0.0.1 for linux/amd64' ] || { echo "browser-host-check: the release's billet is not installed" >&2; fail=1; }
[ "$(as_root cat "$released.release")" = "v0.0.1
$first_sum" ] || { echo "browser-host-check: the release record says '$(as_root cat "$released.release")'" >&2; fail=1; }
[ "$(changed "$work/unmoved.log")" = 0 ] || { echo "browser-host-check: an unmoved pin changed something" >&2; fail=1; }
# A MOVED PIN FAILS ON ITS DOWNLOAD, AND LEAVES WHAT WAS THERE.
[ "$(cat "$work/moved.status")" -ne 0 ] || { echo "browser-host-check: a moved pin fetched nothing" >&2; fail=1; }
download_failure moved || { echo "browser-host-check: a moved pin failed somewhere but its download" >&2; fail=1; }
[ "$(cat "$work/tampered.status")" -ne 0 ] || { echo "browser-host-check: a tampered archive was installed" >&2; fail=1; }
download_failure tampered && download_block tampered | grep -q 'did not match' ||
	{ echo "browser-host-check: a tampered archive failed for another reason than its checksum" >&2; fail=1; }
[ "$(as_root cat "$released")" = 'billet v0.0.1 for linux/amd64' ] || { echo "browser-host-check: a failed fetch changed the billet" >&2; fail=1; }
[ "$(as_root cat "$released.release")" = "v0.0.1
$first_sum" ] || { echo "browser-host-check: a failed fetch changed the record" >&2; fail=1; }
install release:v0.0.4 upgraded "$installs/from-release"
must upgraded
[ "$(as_root cat "$released")" = 'billet v0.0.4 for linux/amd64' ] || { echo "browser-host-check: a moved pin did not replace the billet" >&2; fail=1; }
[ "$(as_root head -n 1 "$released.release")" = v0.0.4 ] || { echo "browser-host-check: a moved pin did not move the record" >&2; fail=1; }

# FROM A RELEASE TOO, A DAMAGED FILE IS FETCHED AND INSTALLED AGAIN under a pin
# that has not moved: its record's digest is what says the bytes are not the
# release's.
printf 'damaged\n' | as_root tee "$released" >/dev/null
install release:v0.0.4 rerepaired "$installs/from-release"
must rerepaired
[ "$(as_root cat "$released")" = 'billet v0.0.4 for linux/amd64' ] || { echo "browser-host-check: a damaged release billet was not installed again" >&2; fail=1; }
if [ "$fail" -ne 0 ]; then
	cat "$work/release.log" "$work/unmoved.log" "$work/moved.log" "$work/tampered.log" "$work/upgraded.log"
	exit 1
fi
echo "browser-host-check: a release installed, an unmoved pin fetched nothing, a moved pin fetched, a tampered archive installed nothing"
