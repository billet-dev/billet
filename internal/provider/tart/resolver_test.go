package tart

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
)

// guestShells are the shells a guest may run a script by: bash is macOS's /bin/sh and dash Ubuntu's, which
// keeps its jobs otherwise.
func guestShells(t *testing.T) []string {
	t.Helper()

	shells := []string{"/bin/sh"}
	for _, name := range []string{"dash", "bash"} {
		if path, err := exec.LookPath(name); err == nil {
			shells = append(shells, path)
		}
	}

	return shells
}

// runGuestScript runs script with nothing on its PATH but what dir holds, and says how long it took.
func runGuestScript(t *testing.T, shell, dir, script string) (string, time.Duration, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), shell, "-c", script)
	cmd.Env = []string{"PATH=" + dir, "HOME=" + dir}

	began := time.Now()
	out, err := cmd.Output()

	return string(out), time.Since(began), err
}

// failingGuest is a guest whose every ask fails, with a sudo that does nothing.
func failingGuest(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	realTools(t, dir)
	resolveFakes(t, dir, false)
	fakeCommand(t, dir, "sudo", "#!/bin/sh\nexit 0\n")

	return dir
}

// AN ASK THAT NEVER RETURNS ENDS WITH THE WINDOW, not with the guest's own timeouts, and nothing left of it
// keeps the script's output open, which tart would wait for (#2774).
func TestTheResolverScriptEndsInTimeWhenACommandHangs(t *testing.T) {
	t.Parallel()

	for _, shell := range guestShells(t) {
		// WHAT ITS BOUNDS ADD UP TO: 12 s for the first ask and 1 for the window, and, where sudo hangs, 20
		// to configure with and 3 to flush with.
		for hangs, bound := range map[string]time.Duration{"getent": 13 * time.Second, "sudo": 23 * time.Second} {
			t.Run(shell+" "+hangs, func(t *testing.T) {
				t.Parallel()

				dir := failingGuest(t)
				// NOT THE HOST'S OWN, whose time the bound below has no room for.
				fakeCommand(t, dir, "ifconfig", "#!/bin/sh\nexit 1\n")
				// IGNORING THE KILL, as root's sudo does one of this account's.
				fakeCommand(t, dir, hangs, "#!/bin/sh\ntrap '' TERM\nsleep 120\n")

				out, took, err := runGuestScript(t, shell, dir, resolverScript([]string{"1.1.1.1"}, 1))
				if err == nil || !strings.Contains(out, "failed\n") {
					t.Fatalf("the script answered %q (%v), want it to fail", out, err)
				}
				if took > bound+4*time.Second {
					t.Fatalf("the script took %s where %s hangs, want about %s", took, hangs, bound)
				}
			})
		}
	}
}

// A RESOLVER THAT ANSWERS LATE IS STILL PROVED, by an ask after the first: the bound ends the wait, and not
// the first failure.
func TestTheResolverScriptGoesOnAskingWithinItsWindow(t *testing.T) {
	t.Parallel()

	for _, shell := range guestShells(t) {
		t.Run(shell, func(t *testing.T) {
			t.Parallel()

			dir := failingGuest(t)
			asked := filepath.Join(dir, "asked")
			fakeCommand(t, dir, "getent", `#!/bin/sh
echo asked >> "`+asked+`"
[ "$(grep -c asked "`+asked+`")" -ge 3 ]
`)

			out, _, err := runGuestScript(t, shell, dir, resolverScript([]string{"1.1.1.1"}, 60))
			if err != nil || strings.TrimSpace(out) != "ok" {
				t.Fatalf("the script answered %q (%v), want ok", out, err)
			}
			if raw, err := os.ReadFile(asked); err != nil || strings.Count(string(raw), "asked") != 3 {
				t.Fatalf("the guest was asked %q (%v), want three times", raw, err)
			}
		})
	}
}

// AN ASK THAT HANGS IS GIVEN UP FOR THE NEXT, which may be answered: the window is not all one ask's.
func TestTheResolverScriptGivesUpAnAskThatHangs(t *testing.T) {
	t.Parallel()

	dir := failingGuest(t)
	asked := filepath.Join(dir, "asked")
	fakeCommand(t, dir, "getent", `#!/bin/sh
echo asked >> "`+asked+`"
[ "$(grep -c asked "`+asked+`")" -ge 3 ] || { sleep 120; exit 1; }
`)

	out, _, err := runGuestScript(t, "/bin/sh", dir, resolverScript([]string{"1.1.1.1"}, 60))
	if err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("the script answered %q (%v), want ok", out, err)
	}
}

// linuxGuest is an `ip` that lists loopback, Docker's bridges and then address, and routes by route.
func linuxGuest(address, route string) string {
	return `#!/bin/sh
case "$*" in
*addr*)
  echo '1: lo    inet 127.0.0.1/8 scope host lo'
  echo '3: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0'
  echo '4: br-1f2e    inet 172.18.0.1/16 brd 172.18.255.255 scope global br-1f2e'
  ` + address + `
  ;;
*route*) ` + route + ` ;;
esac
`
}

// WHAT A FAILED GUEST SAW reaches the launch's error, on either kind of guest: the script is run, and its
// answer read as a launch reads it.
func TestAGuestThatCannotResolveSaysWhatItSaw(t *testing.T) {
	t.Parallel()

	const noAddress = "reported no address of its own"

	for _, tc := range []struct {
		name         string
		fakes        map[string]string
		want, unwant []string
	}{
		{"linux with an address", map[string]string{
			"ip": linuxGuest("echo '2: enp0s1    inet 192.168.64.7/24 metric 100 brd 192.168.64.255 scope global enp0s1'",
				"echo 'default via 192.168.64.1 dev enp0s1'"),
			"scutil": "#!/bin/sh\necho '  nameserver[0] : 1.1.1.1'\n",
			"nc":     "#!/bin/sh\n[ \"$2\" = 8.8.8.8 ]\n",
		}, []string{"address was 192.168.64.7,", "default route: yes", "asked 1.1.1.1,", "at: 1.1.1.1 no, 8.8.8.8 yes"},
			[]string{noAddress, "172.1", "127.0.0.1"}},
		{"linux with only Docker's address", map[string]string{"ip": linuxGuest(":", ":")},
			[]string{noAddress}, []string{"172.1"}},
		{"macos with a self-assigned address", map[string]string{
			"ifconfig": "#!/bin/sh\nprintf 'lo0: flags\\n\\tinet 127.0.0.1 netmask 0xff000000\\nen0: flags\\n\\tinet 169.254.3.4 netmask 0xffff0000\\n'\n",
			"netstat":  "#!/bin/sh\nexit 0\n",
		}, []string{noAddress}, nil},
		{"linux whose list of addresses never ends", map[string]string{"ip": "#!/bin/sh\nexec sleep 120\n"},
			[]string{"address was unknown"}, []string{noAddress}},
		{"linux that could not list its addresses", map[string]string{"ip": "#!/bin/sh\nexit 1\n"},
			[]string{"address was unknown"}, []string{noAddress}},
		{"linux whose own address comes after four that are not", map[string]string{
			"ip": linuxGuest("for n in 1 2 3 4; do echo \"2: e$n    inet 169.254.0.$n/16 scope link e$n\"; done; "+
				"echo '9: enp0s1    inet 192.168.64.7/24 scope global enp0s1'", ":")},
			[]string{"could not resolve"}, []string{noAddress}},
		{"linux with an address of the newer kind alone", map[string]string{
			"ip": linuxGuest("echo '2: enp0s1    inet6 2001:db8::7/64 scope global dynamic'", ":")},
			[]string{"address was 2001:db8::7,", "default route: no"}, []string{noAddress}},
		{"macos with an address and no route", map[string]string{
			"ifconfig": "#!/bin/sh\nprintf 'en0: flags\\n\\tinet 192.168.64.9 netmask 0xffffff00\\n'\n",
			"netstat":  "#!/bin/sh\necho 'Destination Gateway'\n",
			"scutil":   "#!/bin/sh\nexit 0\n",
		}, []string{"address was 192.168.64.9,", "default route: no", "asked unknown", "at: unknown"}, []string{noAddress}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := failingGuest(t)
			for name, body := range tc.fakes {
				fakeCommand(t, dir, name, body)
			}

			given := []string{"1.1.1.1", "8.8.8.8"}

			out, _, err := runGuestScript(t, "/bin/sh", dir, resolverScript(given, 1))
			if err == nil {
				t.Fatalf("the script succeeded: %q", out)
			}

			seen, failed := readGuestNetwork(out)
			if !failed {
				t.Fatalf("the script's answer was not read as a failure: %q", out)
			}

			said := seen.unresolved(given).Error()
			for _, want := range tc.want {
				if !strings.Contains(said, want) {
					t.Errorf("the failure says %q, want %q in it (the guest said %q)", said, want, out)
				}
			}
			for _, unwant := range tc.unwant {
				if strings.Contains(said, unwant) {
					t.Errorf("the failure says %q, want no %q", said, unwant)
				}
			}
		})
	}
}

// A MACOS GUEST'S ADDRESS IS READ THOUGH /sbin IS NOT ON ITS PATH, as tart's guest agent leaves it.
func TestAMacGuestWithoutSbinOnItsPathSaysItsAddress(t *testing.T) {
	t.Parallel()

	for _, shell := range guestShells(t) {
		t.Run(shell, func(t *testing.T) {
			t.Parallel()

			dir, sbin := failingGuest(t), t.TempDir()
			fakeCommand(t, sbin, "ifconfig", "#!/bin/sh\nprintf 'en0: flags\\n\\tinet 192.168.64.9 netmask 0xffffff00\\n'\n")
			fakeCommand(t, dir, "netstat", "#!/bin/sh\necho 'default 192.168.64.1'\n")

			given := []string{"1.1.1.1"}
			script := resolverScript(given, 1)
			if !strings.Contains(script, "/sbin/ifconfig") {
				t.Fatal("the script names no /sbin/ifconfig")
			}

			out, _, err := runGuestScript(t, shell, dir, strings.ReplaceAll(script, "/sbin/ifconfig", shellQuote(sbin+"/ifconfig")))
			if err == nil {
				t.Fatalf("the script succeeded: %q", out)
			}

			seen, failed := readGuestNetwork(out)
			said := seen.unresolved(given).Error()
			if !failed || !strings.Contains(said, "address was 192.168.64.9,") || !strings.Contains(said, "default route: yes") {
				t.Fatalf("the failure says %q, want the guest's address and its route (the guest said %q)", said, out)
			}
		})
	}
}

// NOTHING A GUEST WRITES IS QUOTED: only an address that parses, with no zone, and a yes or a no.
func TestAGuestsNetworkIsNeverQuoted(t *testing.T) {
	t.Parallel()

	const chosen = "GUEST-CHOSEN"

	seen, failed := readGuestNetwork("noise " + chosen + "\nfailed\naddress 10.0.0.1 " + chosen + " fe80::1%" + chosen +
		"\nroute " + chosen + "\nresolver " + chosen + "\nreached " + chosen + " yes\nreached 1.1.1.1 " + chosen +
		"\nreached fe80::1%" + chosen + " no\n" + chosen + " x\naddress " + strings.Repeat("10.0.0.2 ", 500) + "\n")
	if !failed {
		t.Fatal("the answer was not read as a failure")
	}

	said := seen.unresolved([]string{"1.1.1.1"}).Error()
	if strings.Contains(said, chosen) || !strings.Contains(said, "address was 10.0.0.1, 10.0.0.2") || len(said) > 600 {
		t.Fatalf("the failure says %q", said)
	}

	if _, failed := readGuestNetwork("ok\n"); failed {
		t.Fatal("a guest that resolves was read as one that failed")
	}
}

// isolatedLaunch launches an untrusted guest of s's, whose resolvers billet configures.
func isolatedLaunch(t *testing.T, s *stub, grace time.Duration) error {
	t.Helper()

	p := newProvider(t, s)
	p.resolverSeconds, p.resolverGrace = 0, grace
	WithConfig(config.TartConfig{
		UntrustedIsolation: config.IsolationSoftnet, UntrustedDNS: []string{"1.1.1.1"},
	})(p)

	spec := validSpec("billet-lease1")
	spec.Trust = provider.TrustUntrusted

	_, err := p.Launch(t.Context(), spec)

	return err
}

// A LAUNCH FAILS WITH WHAT ITS GUEST SAW, which an exit status alone never said, and delivers no
// registration to it.
func TestALaunchWhoseGuestCannotResolveSaysWhy(t *testing.T) {
	s := newStub(t)
	if err := os.WriteFile(s.resolverSays, []byte("failed\naddressed\nroute no\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := isolatedLaunch(t, s, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "reported no address of its own") {
		t.Fatalf("Launch = %v, want that its guest had no address", err)
	}
	if strings.Contains(s.argv(t), "exec -i ") {
		t.Fatal("the registration was delivered to a guest that cannot resolve")
	}
}

// AN EXEC THAT NEVER RETURNS holds the launch no longer than the script's window and its grace.
func TestALaunchDoesNotWaitForAResolverScriptThatNeverReturns(t *testing.T) {
	s := newStub(t)
	if err := os.WriteFile(s.resolverHangs, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	began := time.Now()

	err := isolatedLaunch(t, s, 500*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "configure the isolated guest's resolver") {
		t.Fatalf("Launch = %v, want the resolver's failure", err)
	}
	if took := time.Since(began); took > time.Minute {
		t.Fatalf("the launch waited %s for a script that never returned", took)
	}
}

// ONLY ITS OWN WORD FOR IT IS A GUEST THAT RESOLVES, whatever else a script that ended well printed.
func TestALaunchWhoseGuestSaysNoPlainOkIsRefused(t *testing.T) {
	s := newStub(t)
	if err := os.WriteFile(s.resolverSays, []byte("not ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := isolatedLaunch(t, s, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "did not say whether it resolves") {
		t.Fatalf("Launch = %v, want it refused for want of an answer", err)
	}
	if strings.Contains(s.argv(t), "exec -i ") {
		t.Fatal("the registration was delivered to a guest that never said it resolves")
	}
}

// A CONFIGURATION THAT DID NOT END IS NEVER PROVED, though a name resolves meanwhile: what is left of it could
// still change the resolvers under the job.
func TestAGuestWhoseResolversWereNeverSetIsRefused(t *testing.T) {
	t.Parallel()

	dir := failingGuest(t)
	asked := filepath.Join(dir, "asked")
	fakeCommand(t, dir, "sudo", "#!/bin/sh\nsleep 120\n")
	fakeCommand(t, dir, "getent", "#!/bin/sh\n[ -e \""+asked+"\" ] && exit 0\necho asked > \""+asked+"\"\nexit 1\n")
	fakeCommand(t, dir, "ip", linuxGuest("echo '2: enp0s1    inet 192.168.64.7/24 scope global enp0s1'", ":"))

	given := []string{"1.1.1.1"}

	out, _, err := runGuestScript(t, "/bin/sh", dir, resolverScript(given, 30))
	if err == nil {
		t.Fatalf("a guest whose resolvers were never set was accepted: %q", out)
	}

	seen, failed := readGuestNetwork(out)
	if !failed || !strings.Contains(seen.unresolved(given).Error(), "did not finish setting its resolvers") {
		t.Fatalf("the failure says %v, want that its resolvers were not set (the guest said %q)",
			seen.unresolved(given), out)
	}
}

// NOTHING THAT SETS THE RESOLVERS IS STILL AT IT ONCE THE GUEST SAID OK, however slow it is within its bound.
func TestNothingStillSetsTheResolversOnceAGuestSaidOk(t *testing.T) {
	t.Parallel()

	for _, shell := range guestShells(t) {
		// THE LAST THING EACH WAY OF SETTING THEM DOES, which must have been reached.
		for kind, last := range map[string]string{
			"macos":            "networksetup -setdnsservers Ethernet 1.1.1.1",
			"systemd-resolved": "systemctl restart systemd-resolved",
			"linux":            "mv -f /etc/resolv.conf.billet /etc/resolv.conf",
		} {
			t.Run(shell+" "+kind, func(t *testing.T) {
				t.Parallel()

				dir := failingGuest(t)
				setters := filepath.Join(dir, "setters")
				// A NAME RESOLVES AS SOON AS A SETTER BEGAN, before it is done, and nothing else takes time.
				fakeCommand(t, dir, "sudo", "#!/bin/sh\ncase \"$*\" in *flushcache*) exit 0 ;; esac\necho began \"$*\" >> \""+setters+"\"\nsleep 1\necho ended >> \""+setters+"\"\n")
				fakeCommand(t, dir, "getent", "#!/bin/sh\n[ -e \""+setters+"\" ]\n")
				if kind == "systemd-resolved" {
					fakeCommand(t, dir, "resolvectl", "#!/bin/sh\nexit 0\n")
				}
				if kind == "macos" {
					fakeCommand(t, dir, "networksetup", "#!/bin/sh\nprintf 'header\\nWi-Fi\\n*Ethernet\\n'\n")
				}

				out, _, err := runGuestScript(t, shell, dir, resolverScript([]string{"1.1.1.1"}, 30))
				raw, readErr := os.ReadFile(setters)
				if err != nil || strings.TrimSpace(out) != "ok" || readErr != nil {
					t.Fatalf("the script answered %q (%v, %v), want ok", out, err, readErr)
				}

				began, ended := strings.Count(string(raw), "began"), strings.Count(string(raw), "ended")
				if !strings.Contains(string(raw), last) || began != ended {
					t.Fatalf("%d setters began and %d had ended when the guest said ok, want all, %q among them: %s",
						began, ended, last, raw)
				}
			})
		}
	}
}

// A GUEST SLOW TO SET ITS RESOLVERS STARTS ALL THE SAME, within the bound.
func TestAGuestSlowToSetItsResolversIsNotRefused(t *testing.T) {
	t.Parallel()

	dir := failingGuest(t)
	set := filepath.Join(dir, "set")
	// TWO SETTERS OF SIX SECONDS, the write and the move.
	fakeCommand(t, dir, "sudo", "#!/bin/sh\ncase \"$*\" in *flushcache*) exit 0 ;; esac\nsleep 6\necho set >> \""+set+"\"\n")
	fakeCommand(t, dir, "getent", "#!/bin/sh\n[ \"$(grep -c set \""+set+"\")\" = 2 ]\n")

	out, _, err := runGuestScript(t, "/bin/sh", dir, resolverScript([]string{"1.1.1.1"}, 5))
	if err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("a guest that took twelve seconds to set its resolvers answered %q (%v), want ok", out, err)
	}
}
