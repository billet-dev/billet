#!/bin/sh
# A CONVERGE THAT CHANGES THE DEPLOYMENT BACKUP'S SCHEDULE STARTS NO BACKUP (2026-12-10).
# On systemd 255 a Persistent timer whose new schedule has a slot elapsed since its last
# trigger runs at once, at a daemon-reload or at a start, the last trigger kept in memory
# while the timer is enabled; the reference controller's backup then held the authority lock
# under the same converge's `billet check`. This converges backup.yml on a real systemd,
# gives the timer a last trigger three hours ago, converges a schedule whose slot was two
# hours ago, and asserts that billet-backup.service never started or queued and that the
# timer waits for the new schedule's next slot; then the same after a converge that
# stopped between the schedule and the stamp; then that a converge changing nothing dates
# nothing. It refuses a host systemd already knows a billet-backup unit or stamp on.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}

if [ "$(uname -s)" != "Linux" ]; then
    echo "backup-schedule-check: skipped on $(uname -s): the timer is systemd's"
    exit 0
fi

units=/etc/systemd/system
dropin=$units/billet-backup.timer.d/schedule.conf
stamp=/var/lib/systemd/timers/stamp-billet-backup.timer

fail() {
    echo "backup-schedule-check: $*" >&2
    exit 1
}

show() {
    TZ=UTC systemctl show "$1" --property="$2" --value
}

# NOT A HOST WITH ITS OWN: a packaged unit anywhere on systemd's path, or a stamp, is
# real state this check's cleanup would take away.
for unit in billet-backup.timer billet-backup.service; do
    [ "$(show "$unit" LoadState)" = not-found ] || fail "systemd already knows $unit, and this check installs and removes its own"
done
if sudo -n test -e "$stamp"; then
    fail "$stamp already exists, and this check makes and removes its own"
fi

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

# Whether the backup ever started or is queued to: its leaving inactive, as systemd
# records it (0 while it never did), and any job systemd holds for it, which a start
# waiting on its After= ordering would be.
started() {
    jobs=$(systemctl list-jobs --no-legend billet-backup.service 2>/dev/null)
    if [ -n "$jobs" ]; then
        echo "queued: $jobs"
    else
        show billet-backup.service InactiveExitTimestampMonotonic
    fi
}

mtime() {
    sudo -n stat -c %Y "$1"
}

# The timer waits for the changed schedule's next slot.
waits_for_passed() {
    next=$(show billet-backup.timer NextElapseUSecRealtime)
    case "$next" in
    *" ${passed%:00}:"*) ;;
    *) fail "$1: the timer waits for $next, not the changed schedule's next $passed" ;;
    esac
}

ahead=$(date -u -d '+6 hours' +%H:%M:00)
passed=$(date -u -d '-2 hours' +%H:%M:00)

# A timer on ahead's schedule with a last trigger three hours ago, read by its start:
# ahead's last slot was eighteen hours ago, before it, so nothing is owed.
armed_on_ahead() {
    converge "*-*-* $ahead UTC"
    sudo -n touch -d '3 hours ago' "$stamp"
    sudo -n systemctl restart billet-backup.timer
    sleep 3
    [ "$(show billet-backup.timer ActiveState)" = active ] || fail "the timer is not active on $ahead"
    [ -n "$(show billet-backup.timer LastTriggerUSec)" ] || fail "the timer did not read its last trigger from its stamp"
    [ "$(started)" = 0 ] || fail "the backup started before the schedule changed, so this check proves nothing"
}

# THE CHANGE: passed's slot today is after the last trigger and before now, the slot a
# reload or a start that knows the last trigger catches up on.
armed_on_ahead
changed_at=$(date +%s)
converge "*-*-* $passed UTC"
sleep 5
[ "$(started)" = 0 ] || fail "the converge that changed the schedule to $passed started a backup: $(started)"
[ "$(show billet-backup.timer ActiveState)" = active ] || fail "the timer is not active after the schedule changed"
waits_for_passed "after the change"
[ "$(mtime "$stamp")" -ge "$changed_at" ] || fail "the schedule's change left the timer's last trigger as it was"
sudo -n cp "$dropin" "$work/passed.conf"

# A CONVERGE THAT STOPPED BETWEEN THE SCHEDULE AND THE STAMP: the timer stopped, passed's
# schedule written and read, the stamp three hours old. The next converge's template
# changes nothing, and its start would read that stamp.
armed_on_ahead
sudo -n systemctl stop billet-backup.timer
sudo -n cp "$work/passed.conf" "$dropin"
sudo -n systemctl daemon-reload
resumed_at=$(date +%s)
converge "*-*-* $passed UTC"
sleep 5
[ "$(started)" = 0 ] || fail "the converge after one that stopped short started a backup: $(started)"
[ "$(show billet-backup.timer ActiveState)" = active ] || fail "the timer is not active after the converge that resumed"
waits_for_passed "after the converge that resumed"
[ "$(mtime "$stamp")" -ge "$resumed_at" ] || fail "the converge that resumed left the timer's last trigger as it was"

# A CONVERGE THAT CHANGES NOTHING stops nothing and dates nothing: the schedule older than
# the last trigger, as a schedule written before the timer last ran is.
sudo -n touch -d '2 hours ago' "$dropin"
sudo -n touch -d '1 hour ago' "$stamp"
kept=$(mtime "$stamp")
sudo -n systemctl restart billet-backup.timer
sleep 2
converge "*-*-* $passed UTC"
[ "$(mtime "$stamp")" = "$kept" ] || fail "a converge that changed nothing dated the timer's last trigger"
[ "$(started)" = 0 ] || fail "a converge that changed nothing started a backup: $(started)"

echo "backup-schedule-check: a changed schedule started no backup, also after a converge that stopped short, and waits for $next"
