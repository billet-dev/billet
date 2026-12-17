package deploy_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// packageGuard bounds a package test's use of Docker. It is a failure guard and
// never a condition: a correct run takes under a second on an idle host and has
// taken 59.8 s under CI's load (2026-10-22), against the minute these tests had,
// which killed one 22 times between 2026-10-04 and 2026-10-14 (#188); a script
// that hangs waits forever.
const packageGuard = 10 * time.Minute

// packageDocker skips the test where Docker or the ubuntu:24.04 image is absent,
// and returns the guard's context for the test's container. A daemon that did
// not answer within the guard is a failure, never an absence.
func packageDocker(t *testing.T) context.Context {
	t.Helper()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("Docker is required to execute the package scripts on Linux")
	}
	ctx, cancel := context.WithTimeout(t.Context(), packageGuard)
	t.Cleanup(cancel)
	if err := exec.CommandContext(ctx, "docker", "image", "inspect", "ubuntu:24.04").Run(); err != nil {
		if ctx.Err() != nil {
			t.Fatalf("Docker did not say within %s whether ubuntu:24.04 is here: %v", packageGuard, err)
		}
		t.Skipf("a local ubuntu:24.04 image and Docker daemon are required: %v", err)
	}

	return ctx
}

// removeOnCleanup removes the named container once the test ends, and proves it
// gone. A removal already in progress is the run's own --rm, which a container
// killed by its guard is also given, and it can still fail, so it is asked
// again until Docker says there is no such container.
func removeOnCleanup(t *testing.T, name string) {
	t.Helper()

	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer stop()
		for {
			out, err := exec.CommandContext(cleanup, "docker", "rm", "-f", name).CombinedOutput()
			if err == nil || strings.Contains(string(out), "No such container:") {
				return
			}
			if !strings.Contains(string(out), "is already in progress") || cleanup.Err() != nil {
				t.Errorf("remove the package-test container %s: %v: %s", name, err, out)

				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

func TestPackageKeepsPrivilegedStateOutsideTheServiceAccountsAuthority(t *testing.T) {
	t.Parallel()

	ctx := packageDocker(t)
	script, err := filepath.Abs("scripts/postinstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	name := "billet-package-permissions-" + filepath.Base(filepath.Dir(t.TempDir()))
	removeOnCleanup(t, name)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none",
		"--name", name, "--mount", "type=bind,src="+script+",dst=/postinstall.sh,readonly",
		"-i", "ubuntu:24.04", "sh", "-eu")
	cmd.Stdin = strings.NewReader(`
sh /postinstall.sh
mkdir -m 700 /var/lib/billet/upgrades /var/lib/billet/server
chown billet:billet /var/lib/billet/server
test "$(stat -c '%U:%G %a' /var/lib/billet)" = 'root:root 755'
runuser -u billet -- touch /var/lib/billet/server/ledger-fixture
if runuser -u billet -- mv /var/lib/billet/upgrades /var/lib/billet/replaced; then
    echo 'service account replaced privileged state' >&2
    exit 1
fi
if runuser -u billet -- mkdir /var/lib/billet/new-root-state; then
    echo 'service account planted privileged state' >&2
    exit 1
fi
sh /postinstall.sh
test "$(stat -c '%U:%G %a' /var/lib/billet)" = 'root:root 755'
test "$(stat -c '%U:%G %a' /var/lib/billet/server)" = 'billet:billet 700'
test -f /var/lib/billet/server/ledger-fixture
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package privilege boundary: %v\n%s", err, out)
	}
}

// TestPackageSeedsTheNeedrestartExclusionOnlyWhereNeedrestartIs executes the
// postinstall in a container: nothing appears on a host without needrestart,
// the shipped drop-in appears where /etc/needrestart exists (and needrestart's
// own loader, `defined(do $fn)` under perl, accepts it and excludes billet's
// units and nothing else), a reinstall leaves it alone and leaves no temporary
// file, and an operator's file or symlink at the name is never replaced.
func TestPackageSeedsTheNeedrestartExclusionOnlyWhereNeedrestartIs(t *testing.T) {
	t.Parallel()

	ctx := packageDocker(t)
	script, err := filepath.Abs("scripts/postinstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	dropIn, err := filepath.Abs("needrestart.conf")
	if err != nil {
		t.Fatal(err)
	}
	name := "billet-package-needrestart-" + filepath.Base(filepath.Dir(t.TempDir()))
	removeOnCleanup(t, name)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none",
		"--name", name,
		"--mount", "type=bind,src="+script+",dst=/postinstall.sh,readonly",
		"--mount", "type=bind,src="+dropIn+",dst=/usr/share/billet/needrestart.conf,readonly",
		"-i", "ubuntu:24.04", "sh", "-eu")
	cmd.Stdin = strings.NewReader(`
sh /postinstall.sh
if [ -e /etc/needrestart ]; then
    echo 'the package created /etc/needrestart on a host without needrestart' >&2
    exit 1
fi

mkdir /etc/needrestart
sh /postinstall.sh
cmp /usr/share/billet/needrestart.conf /etc/needrestart/conf.d/90-billet.conf
test "$(stat -c '%U:%G %a' /etc/needrestart/conf.d/90-billet.conf)" = 'root:root 644'
test "$(stat -c '%U:%G %a' /etc/needrestart/conf.d)" = 'root:root 755'
perl -e '
    our %nrconf;
    die "needrestart would refuse it: $@ $!" unless defined(do "/etc/needrestart/conf.d/90-billet.conf");
    my @res = keys %{$nrconf{override_rc}};
    die "override_rc has @res" unless @res == 1;
    for my $unit ("billet-node.service", "billet-server.service", "billet-dnsmasq\@billet0.service") {
        die "$unit is not excluded" unless $unit =~ /$res[0]/ && $nrconf{override_rc}{$res[0]} == 0;
    }
    for my $unit ("ssh.service", "docker.service", "my-billet-node.service") {
        die "$unit is excluded" if $unit =~ /$res[0]/;
    }
'
inode=$(stat -c %i /etc/needrestart/conf.d/90-billet.conf)
sh /postinstall.sh
test "$(stat -c %i /etc/needrestart/conf.d/90-billet.conf)" = "${inode}"
test "$(ls -A /etc/needrestart/conf.d)" = '90-billet.conf'

printf 'operator\n' >/etc/needrestart/conf.d/90-billet.conf
sh /postinstall.sh
test "$(cat /etc/needrestart/conf.d/90-billet.conf)" = 'operator'

rm /etc/needrestart/conf.d/90-billet.conf
ln -s /nowhere /etc/needrestart/conf.d/90-billet.conf
sh /postinstall.sh
test "$(readlink /etc/needrestart/conf.d/90-billet.conf)" = '/nowhere'
test ! -e /nowhere
rm /etc/needrestart/conf.d/90-billet.conf

# A FAILURE IS REPORTED AND NEVER ENDS THE INSTALL, and a file that appears at
# the name between the check and the publication is never overwritten. The
# mktemp shim acts only on the drop-in's temporary name: it fails, or it makes
# the temporary file and then plants an operator's file at the destination.
mkdir /shim
cat >/shim/mktemp <<'SHIM'
#!/bin/sh
case "$1" in
    /etc/needrestart/conf.d/90-billet.conf.*) ;;
    *) exec /usr/bin/mktemp "$@" ;;
esac
if [ "${SHIM_MODE}" = fail ]; then
    exit 1
fi
made=$(/usr/bin/mktemp "$@") || exit 1
printf 'raced\n' >/etc/needrestart/conf.d/90-billet.conf
printf '%s\n' "${made}"
SHIM
chmod 0755 /shim/mktemp

SHIM_MODE=fail PATH="/shim:${PATH}" sh /postinstall.sh 2>/failed.err
grep -F '/etc/needrestart/conf.d/90-billet.conf could not be installed' /failed.err
test -z "$(ls -A /etc/needrestart/conf.d)"

SHIM_MODE=race PATH="/shim:${PATH}" sh /postinstall.sh 2>/raced.err
grep -F '/etc/needrestart/conf.d/90-billet.conf could not be installed' /raced.err
test "$(cat /etc/needrestart/conf.d/90-billet.conf)" = 'raced'
test "$(ls -A /etc/needrestart/conf.d)" = '90-billet.conf'
rm /etc/needrestart/conf.d/90-billet.conf

rmdir /etc/needrestart/conf.d
touch /etc/needrestart/conf.d
sh /postinstall.sh 2>/blocked.err
grep -F '/etc/needrestart/conf.d/90-billet.conf could not be installed' /blocked.err
test -f /etc/needrestart/conf.d
test ! -s /etc/needrestart/conf.d
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package needrestart exclusion: %v\n%s", err, out)
	}
}

// TestPackageCreatesTheHostLockDirectoryWhereSystemdRuns executes the
// postinstall in a container: where systemd runs, it reloads systemd and then
// asks systemd-tmpfiles to create the entry the package installs, exactly once
// and by its path, before the timers are armed; a
// failure is said and never ends the install, because the next boot creates the
// directory; and where systemd is not running (an image build, a chroot) it
// asks nothing. Stand-ins answer for systemctl and systemd-tmpfiles, whose real
// effect on the entry is measured against systemd in
// internal/lifeops's real-systemd test.
func TestPackageCreatesTheHostLockDirectoryWhereSystemdRuns(t *testing.T) {
	t.Parallel()

	ctx := packageDocker(t)
	script, err := filepath.Abs("scripts/postinstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	name := "billet-package-tmpfiles-" + filepath.Base(filepath.Dir(t.TempDir()))
	removeOnCleanup(t, name)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none",
		"--name", name, "--mount", "type=bind,src="+script+",dst=/postinstall.sh,readonly",
		"-i", "ubuntu:24.04", "sh", "-eu")
	cmd.Stdin = strings.NewReader(`
mkdir /shim
printf '#!/bin/sh\nprintf "systemctl %%s\\n" "$*" >>/calls\n[ "$1" != daemon-reload ] || exit "${RELOAD_EXIT:-0}"\n[ "$1" != is-active ] || exit "${IS_ACTIVE_EXIT:-3}"\nexit 0\n' >/shim/systemctl
printf '#!/bin/sh\nprintf "%%s\\n" "$*" >>/tmpfiles.argv\nprintf "tmpfiles\\n" >>/calls\nexit "${TMPFILES_EXIT:-0}"\n' >/shim/systemd-tmpfiles
chmod 0755 /shim/systemctl /shim/systemd-tmpfiles

PATH="/shim:${PATH}" sh /postinstall.sh
if [ -e /tmpfiles.argv ]; then
    echo 'the package asked systemd-tmpfiles for something where systemd is not running' >&2
    exit 1
fi

mkdir -p /run/systemd/system
# A billet that answers the authority status open, so the unit decisions run
# and arm the timers.
printf '#!/bin/sh\necho "{\\"closed\\":false}"\n' >/usr/bin/billet
chmod 0755 /usr/bin/billet
rm -f /calls
PATH="/shim:${PATH}" sh /postinstall.sh
test "$(cat /tmpfiles.argv)" = '--create /usr/lib/tmpfiles.d/billet.conf'

# AFTER A RELOAD, so a stop under the old loaded unit no longer removes it,
# and BEFORE THE TIMERS ARE ARMED: the image refresh requires the directory.
reload_at=$(grep -n '^systemctl daemon-reload$' /calls | head -n 1 | cut -d: -f1)
tmpfiles_at=$(grep -n '^tmpfiles$' /calls | cut -d: -f1)
timer_at=$(grep -n 'enable --now billet-images-refresh.timer' /calls | cut -d: -f1)
if [ -z "${reload_at}" ] || [ -z "${tmpfiles_at}" ] || [ -z "${timer_at}" ] ||
    [ "${reload_at}" -ge "${tmpfiles_at}" ] || [ "${tmpfiles_at}" -ge "${timer_at}" ]; then
    echo "the directory was not made between a reload and the image refresh's timer:" >&2
    cat /calls >&2
    exit 1
fi

# THE GATEWAY: a stopped one is never restarted, a running one is on a configure, and
# none is on an aborted removal, whose old package is still the one installed.
if grep -q 'try-restart' /calls; then
    echo "the package restarted a gateway that was not running:" >&2
    cat /calls >&2
    exit 1
fi
rm -f /calls
IS_ACTIVE_EXIT=0 PATH="/shim:${PATH}" sh /postinstall.sh configure
restart_at=$(grep -n '^systemctl try-restart billet-gateway.service$' /calls | head -n 1 | cut -d: -f1)
reload_before=$(head -n "${restart_at:-0}" /calls | grep -c '^systemctl daemon-reload$' || true)
if [ -z "${restart_at}" ] || [ "${reload_before}" -eq 0 ]; then
    echo "the package did not restart a running gateway onto its binary after a reload:" >&2
    cat /calls >&2
    exit 1
fi
rm -f /calls
IS_ACTIVE_EXIT=0 PATH="/shim:${PATH}" sh /postinstall.sh abort-remove
if grep -q 'try-restart' /calls; then
    echo "the package restarted the gateway on an aborted removal:" >&2
    cat /calls >&2
    exit 1
fi

rm /tmpfiles.argv
TMPFILES_EXIT=1 PATH="/shim:${PATH}" sh /postinstall.sh 2>/tmpfiles.err
test "$(cat /tmpfiles.argv)" = '--create /usr/lib/tmpfiles.d/billet.conf'
grep -F '/run/billet/locks could not be created now' /tmpfiles.err

# A RELOAD THAT FAILED IS SAID, with the order to run both in, and the
# directory is still made.
rm /tmpfiles.argv
RELOAD_EXIT=1 PATH="/shim:${PATH}" sh /postinstall.sh 2>/reload.err
test "$(cat /tmpfiles.argv)" = '--create /usr/lib/tmpfiles.d/billet.conf'
grep -F 'systemd could not be reloaded' /reload.err
grep -F 'systemctl daemon-reload && systemd-tmpfiles --create /usr/lib/tmpfiles.d/billet.conf' /reload.err
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package host lock directory: %v\n%s", err, out)
	}
}

// TestPackageHoldsTheUpdateTimersToTheConfigurationsWord executes the postinstall in a
// container under a billet whose answer inside the lifecycle lock differs from the one before
// it, so only the locked answer can decide (#2222): "disable" disables and stops both and
// enables neither, so a pinned host's package upgrade (its pin moving) leaves nothing scheduled
// that could act on a release, and refuses a timer naming an [Install] Also=; "leave" and a word
// the package does not know touch neither timer at all; "enable", and an answer without the
// field (an older billet's), enable both; and a retired controller's closed answer touches
// neither whatever it says of the timers.
func TestPackageHoldsTheUpdateTimersToTheConfigurationsWord(t *testing.T) {
	t.Parallel()

	ctx := packageDocker(t)
	script, err := filepath.Abs("scripts/postinstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	name := "billet-package-timers-" + filepath.Base(filepath.Dir(t.TempDir()))
	removeOnCleanup(t, name)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--network=none",
		"--name", name, "--mount", "type=bind,src="+script+",dst=/postinstall.sh,readonly",
		"-i", "ubuntu:24.04", "sh", "-eu")
	cmd.Stdin = strings.NewReader(`
mkdir /shim
cat >/shim/systemctl <<'SHIM'
#!/bin/sh
printf "systemctl %s\n" "$*" >>/calls
[ "$1" != is-active ] || exit 3
last=""
for a in "$@"; do last=$a; done
if [ "$1" = show ]; then
    [ "${last}" != "${UNREADABLE_TIMER:-}" ] || exit 1
    if [ "${last}" = "${ABSENT_TIMER:-}" ]; then
        all='LoadState=not-found ActiveState=inactive UnitFileState= ConsistsOf= BoundBy= RequiredBy= RequisiteOf= PropagatesStopTo= OnSuccess= SuccessAction=none Wants= Requires= BindsTo= Requisite='
    elif [ "${last}" = "${CARRIED_TIMER:-}" ]; then
        all='LoadState=loaded ActiveState=active UnitFileState=enabled ConsistsOf= BoundBy= RequiredBy=billet-server.service RequisiteOf= PropagatesStopTo= OnSuccess= SuccessAction=none Wants= Requires= BindsTo= Requisite='
    elif [ "${last}" = "${INCOMPLETE_TIMER:-}" ]; then
        all='LoadState=loaded ActiveState=active UnitFileState=enabled ConsistsOf= BoundBy='
    else
        all='LoadState=loaded ActiveState=active UnitFileState=enabled ConsistsOf= BoundBy= RequiredBy= RequisiteOf= PropagatesStopTo= OnSuccess= SuccessAction=none Wants= Requires=sysinit.target BindsTo= Requisite='
    fi
    # A RELOAD THAT BRINGS AN OVERRIDE IN: once the timer was disabled (a reload), it answers as
    # reaching a service.
    if [ "${last}" = "${LATE_TIMER:-}" ] && grep -qx "systemctl disable ${last}" /calls 2>/dev/null; then
        all='LoadState=loaded ActiveState=active UnitFileState=disabled ConsistsOf= BoundBy= RequiredBy=billet-server.service RequisiteOf= PropagatesStopTo= OnSuccess= SuccessAction=none Wants= Requires= BindsTo= Requisite='
    fi
    if [ "${last}" = "${REQUISITE_TIMER:-}" ]; then
        all='LoadState=loaded ActiveState=active UnitFileState=enabled ConsistsOf= BoundBy= RequiredBy= RequisiteOf=billet-server.service PropagatesStopTo= OnSuccess= SuccessAction=none Wants= Requires= BindsTo= Requisite='
    fi
    if [ "${last}" = "${UNNEEDED_TIMER:-}" ]; then
        all='LoadState=loaded ActiveState=active UnitFileState=enabled ConsistsOf= BoundBy= RequiredBy= RequisiteOf= PropagatesStopTo= OnSuccess= SuccessAction=none Wants=billet-helper.service Requires=sysinit.target BindsTo= Requisite='
    fi
    case "${last}" in
        sysinit.target) all='StopWhenUnneeded=no' ;;
        billet-helper.service) all='StopWhenUnneeded=yes' ;;
    esac
    # ONLY WHAT WAS ASKED, as systemctl show --property answers, the values alone under --value.
    value=no
    for a in "$@"; do [ "${a}" != --value ] || value=yes; done
    for a in "$@"; do
        case "${a}" in
            --property=*)
                want=${a#--property=}
                for kv in ${all}; do
                    [ "${kv%%=*}" = "${want}" ] || continue
                    if [ "${value}" = yes ]; then printf '%s\n' "${kv#*=}"; else printf '%s\n' "${kv}"; fi
                done
                ;;
        esac
    done
    exit 0
fi
if [ "$1" = cat ]; then
    [ "$2" != "${UNCATTABLE_TIMER:-}" ] || exit 1
    printf '[Timer]\nOnCalendar=daily\n[Install]\nWantedBy=timers.target\n'
    [ "$2" != "${ALSO_TIMER:-}" ] || printf 'Also=billet-backup.timer\n'
    exit 0
fi
exit 0
SHIM
printf '#!/bin/sh\nexit 0\n' >/shim/systemd-tmpfiles
chmod 0755 /shim/systemctl /shim/systemd-tmpfiles
mkdir -p /run/systemd/system

# answer FIRST LOCKED: billet answers FIRST to the call before the lifecycle lock and LOCKED to
# the one inside it, so a script deciding from the first answer is seen.
answer() {
    printf '%s\n' "$1" >/answer.first
    printf '%s\n' "$2" >/answer.locked
    cat >/usr/bin/billet <<'FAKE'
#!/bin/sh
if [ -e /answered ]; then cat /answer.locked; else : >/answered; cat /answer.first; fi
FAKE
    chmod 0755 /usr/bin/billet
    rm -f /calls /answered
}

timer_calls() {
    grep -E '(enable|disable|start|stop) (--now )?billet-(upgrade|images-refresh)[.]timer' /calls || true
}

answer '{"closed":false,"update_timers":"enable"}' '{"closed":false,"update_timers":"disable"}'
PATH="/shim:${PATH}" sh /postinstall.sh 2>/disable.err
for timer in billet-upgrade.timer billet-images-refresh.timer; do
    grep -qx "systemctl disable ${timer}" /calls && grep -qx "systemctl stop ${timer}" /calls ||
        { echo "disable did not disable and stop ${timer}:" >&2; cat /calls >&2; exit 1; }
done
if grep -q 'enable --now billet-\(upgrade\|images\)' /calls; then
    echo "a pinned host's timers were enabled:" >&2; cat /calls >&2; exit 1
fi

answer '{"closed":false,"update_timers":"enable"}' '{"closed":false,"update_timers":"disable"}'
ALSO_TIMER=billet-upgrade.timer PATH="/shim:${PATH}" sh /postinstall.sh 2>/also.err
if grep -qx 'systemctl disable billet-upgrade.timer' /calls; then
    echo "a timer naming an Also= was disabled:" >&2; cat /calls >&2; exit 1
fi
grep -qx 'systemctl disable billet-images-refresh.timer' /calls
grep -F 'names an [Install] Also=' /also.err

# NOTHING ACTED ON BUT WHAT WAS READ: a timer whose stop would carry to a service, or one systemd
# could not be asked about, is not disabled; one it says is not installed is left quietly.
for var in CARRIED_TIMER UNREADABLE_TIMER ABSENT_TIMER INCOMPLETE_TIMER UNCATTABLE_TIMER UNNEEDED_TIMER REQUISITE_TIMER; do
    answer '{"closed":false,"update_timers":"enable"}' '{"closed":false,"update_timers":"disable"}'
    env "${var}=billet-upgrade.timer" PATH="/shim:${PATH}" sh /postinstall.sh 2>/held.err
    if grep -qx -e 'systemctl disable billet-upgrade.timer' -e 'systemctl stop billet-upgrade.timer' /calls; then
        echo "${var}: the upgrade timer was disabled:" >&2; cat /calls >&2; exit 1
    fi
    grep -qx 'systemctl disable billet-images-refresh.timer' /calls
    if [ "${var}" = ABSENT_TIMER ] && grep -q -e 'billet-upgrade.timer could not be read' -e 'billet-upgrade.timer names' /held.err; then
        echo "an absent timer was said as a refusal:" >&2; cat /held.err >&2; exit 1
    fi
done

# THE STOP IS GUARDED AGAIN AFTER THE DISABLE'S RELOAD: a timer whose reload brought in a stop that
# reaches a service is disabled but never stopped.
answer '{"closed":false,"update_timers":"enable"}' '{"closed":false,"update_timers":"disable"}'
LATE_TIMER=billet-upgrade.timer PATH="/shim:${PATH}" sh /postinstall.sh 2>/late.err
grep -qx 'systemctl disable billet-upgrade.timer' /calls
if grep -qx 'systemctl stop billet-upgrade.timer' /calls; then
    echo "a timer whose reload made its stop reach a service was stopped:" >&2; cat /calls >&2; exit 1
fi

for locked in '{"closed":false,"update_timers":"leave"}' '{"closed":false,"update_timers":"later"}' \
    '{"closed":true,"update_timers":"disable"}'; do
    answer '{"closed":false,"update_timers":"enable"}' "${locked}"
    PATH="/shim:${PATH}" sh /postinstall.sh 2>/left.err
    if [ -n "$(timer_calls)" ]; then
        echo "${locked} moved a timer:" >&2; cat /calls >&2; exit 1
    fi
done

for locked in '{"closed":false,"update_timers":"enable"}' '{"closed":false}'; do
    answer '{"closed":false,"update_timers":"disable"}' "${locked}"
    PATH="/shim:${PATH}" sh /postinstall.sh
    for timer in billet-upgrade.timer billet-images-refresh.timer; do
        grep -qx "systemctl enable --now ${timer}" /calls || { echo "${locked} did not enable ${timer}:" >&2; cat /calls >&2; exit 1; }
    done
    if grep -q 'systemctl disable billet-' /calls; then
        echo "${locked} disabled a timer:" >&2; cat /calls >&2; exit 1
    fi
done
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package update timers: %v\n%s", err, out)
	}
}
