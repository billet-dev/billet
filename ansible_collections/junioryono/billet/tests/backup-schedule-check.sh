#!/bin/sh
# A CONVERGE THAT CHANGES THE DEPLOYMENT BACKUP'S SCHEDULE STARTS NO BACKUP (2026-12-10).
# On systemd 255 a Persistent timer whose new schedule has a slot elapsed since its last
# trigger runs at once, at a daemon-reload or at a start, the last trigger kept in memory
# while the timer is enabled; the reference controller's backup then held the authority lock
# under the same converge's `billet check`. This converges backup.yml on a real systemd,
# gives the timer a last trigger three hours ago, converges a schedule whose slot was two
# hours ago, and asserts that billet-backup.service never started and that the timer
# waits for the new schedule's next slot. It refuses a host whose billet-backup units it
# did not install.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}

if [ "$(uname -s)" != "Linux" ]; then
    echo "backup-schedule-check: skipped on $(uname -s): the timer is systemd's"
    exit 0
fi

units=/etc/systemd/system
stamp=/var/lib/systemd/timers/stamp-billet-backup.timer

fail() {
    echo "backup-schedule-check: $*" >&2
    exit 1
}

for unit in billet-backup.timer billet-backup.service; do
    if [ -e "$units/$unit" ]; then
        fail "$units/$unit is already installed, and this check installs and removes its own"
    fi
done

work=$(mktemp -d)

cleanup() {
    status=$?
    trap - EXIT INT TERM
    sudo -n systemctl stop billet-backup.timer billet-backup.service 2>/dev/null || true
    sudo -n systemctl disable billet-backup.timer 2>/dev/null || true
    sudo -n rm -rf "$units/billet-backup.timer" "$units/billet-backup.service" "$units/billet-backup.timer.d" "$stamp"
    sudo -n systemctl daemon-reload || true
    sudo -n systemctl reset-failed billet-backup.service billet-backup.timer 2>/dev/null || true
    rm -rf "$work"
    exit "$status"
}
trap cleanup EXIT INT TERM

# THE EXTRA VARIABLES AS JSON: key=value splits a calendar expression at its spaces.
converge() {
    ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections" \
        ansible-playbook -i localhost, -e "{\"gate_state_dir\": \"$work\", \"gate_on_calendar\": \"$1\"}" \
        "$here/backup-schedule-check.yml" >"$work/converge.log" 2>&1 ||
        { cat "$work/converge.log" >&2; fail "the converge onto $1 failed"; }
}

show() {
    TZ=UTC systemctl show "$1" --property="$2" --value
}

# The service's start, as systemd records it: 0 while it never left inactive.
started() {
    show billet-backup.service InactiveExitTimestampMonotonic
}

ahead=$(date -u -d '+6 hours' +%H:%M:00)
passed=$(date -u -d '-2 hours' +%H:%M:00)

converge "*-*-* $ahead UTC"

# A last trigger three hours ago, read by the timer's start: ahead's last slot was
# eighteen hours ago, before it, so nothing is owed yet.
sudo -n touch -d '3 hours ago' "$stamp"
sudo -n systemctl restart billet-backup.timer
sleep 3

[ "$(show billet-backup.timer ActiveState)" = active ] || fail "the timer is not active after the first converge"
[ -n "$(show billet-backup.timer LastTriggerUSec)" ] || fail "the timer did not read its last trigger from its stamp"
[ "$(started)" = 0 ] || fail "the backup started before the schedule changed, so this check proves nothing"

# THE CHANGE: passed's slot today is after the last trigger and before now, the slot a
# reload or a start that knows the last trigger catches up on.
changed_at=$(date +%s)
converge "*-*-* $passed UTC"
sleep 5

[ "$(started)" = 0 ] || fail "the converge that changed the schedule to $passed started a backup"
[ "$(show billet-backup.timer ActiveState)" = active ] || fail "the timer is not active after the schedule changed"

next=$(show billet-backup.timer NextElapseUSecRealtime)
case "$next" in
*" ${passed%:00}:"*) ;;
*) fail "the timer waits for $next, not the changed schedule's next $passed" ;;
esac

# The change dated the last trigger: it is no older than the converge that made it.
[ "$(sudo -n stat -c %Y "$stamp")" -ge "$changed_at" ] || fail "the schedule's change left the timer's last trigger as it was"

# A converge that changes nothing stops nothing and dates nothing.
sudo -n touch -d '1 hour ago' "$stamp"
kept=$(sudo -n stat -c %Y "$stamp")
sudo -n systemctl restart billet-backup.timer
sleep 2
converge "*-*-* $passed UTC"
[ "$(sudo -n stat -c %Y "$stamp")" = "$kept" ] || fail "a converge that changed nothing dated the timer's last trigger"
[ "$(started)" = 0 ] || fail "a converge that changed nothing started a backup"

echo "backup-schedule-check: a changed schedule started no backup, and waits for $next"
