package actions_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// REACH aws-ssm (#2359): the hosts are judged by their rendered SSM connection and proved
// by a ping module over it, never by nc or an SSH pin, and the transfer bucket the inputs
// name reaches every Ansible call of the run, the guard's release included.

// ssmDebugLine is one host's answer from the fake `ansible -m debug -o` for reach
// aws-ssm's render.
func ssmDebugLine(host string, fields map[string]string) string {
	doc := map[string]string{
		"connection": "amazon.aws.aws_ssm",
		"instance":   "i-0123456789abcdef0",
		"region":     "us-west-2",
		"bucket":     "browsers-converge-transfer",
		"sse":        "aws:kms",
		"kms":        "alias/browsers-converge-transfer",
		"plugin":     "@PLUGIN@",
	}
	for k, v := range fields {
		doc[k] = v
	}
	inner, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	outer, err := json.Marshal(map[string]string{"msg": string(inner)})
	if err != nil {
		panic(err)
	}
	return host + " | SUCCESS => " + string(outer)
}

func ssmRun(r convergeRun) convergeRun {
	r.reach = "aws-ssm"
	if r.debug == "" {
		r.debug = ssmDebugLine("cp-1", map[string]string{"instance": "i-0aaaaaaaaaaaaaaa1"}) + "\n" +
			ssmDebugLine("node-a", map[string]string{"instance": "i-0bbbbbbbbbbbbbbb2"}) + "\n"
	}
	if r.ping == "" {
		r.ping = `cp-1 | SUCCESS => {"changed": false, "ping": "pong"}` + "\n" +
			`node-a | SUCCESS => {"changed": false, "ping": "pong"}` + "\n"
	}
	return r
}

func TestReachAWSSSMProvesEachHostBySessionAndNeverBySSH(t *testing.T) {
	t.Parallel()
	f := newConvergeFixture(t)

	out, err := f.run(t, ssmRun(convergeRun{ssmBucket: "browsers-converge-transfer", ssmKMS: "alias/browsers-converge-transfer"}))
	if err != nil {
		t.Fatalf("a reachable SSM fleet was refused: %v\n%s", err, out)
	}
	calls := string(readRecorded(t, f.calls))
	if strings.Contains(calls, "\nnc ") || strings.HasPrefix(calls, "nc ") {
		t.Errorf("reach aws-ssm probed a host with nc:\n%s", calls)
	}
	ping := strings.Index(calls, "ansible.builtin.ping")
	converge := strings.Index(calls, "ansible-playbook -i")
	for converge >= 0 && strings.Contains(calls[converge:strings.IndexByte(calls[converge:], '\n')+converge], "--list-hosts") {
		next := strings.Index(calls[converge+1:], "ansible-playbook -i")
		if next < 0 {
			converge = -1
			break
		}
		converge += next + 1
	}
	if ping < 0 || converge < 0 || ping > converge {
		t.Errorf("the session proof did not run before the playbook (ping at %d, playbook at %d):\n%s", ping, converge, calls)
	}
	for _, host := range []string{"cp-1", "node-a"} {
		if !strings.Contains(out, "reached "+host+" over SSM") {
			t.Errorf("the run does not say it reached %s over SSM:\n%s", host, out)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, ".ssh", "known_hosts")); !os.IsNotExist(err) {
		t.Errorf("reach aws-ssm touched known_hosts: %v", err)
	}

	vars := filepath.Join(f.runnerTm, "billet-aws-ssm-vars.json")
	var got map[string]string
	if err := json.Unmarshal(readRecorded(t, vars), &got); err != nil {
		t.Fatal(err)
	}
	plugin := filepath.Join(f.runnerTm, "billet-ssm-plugin", "usr", "local", "sessionmanagerplugin", "bin", "session-manager-plugin")
	if got["ansible_aws_ssm_bucket_name"] != "browsers-converge-transfer" ||
		got["ansible_aws_ssm_bucket_sse_mode"] != "aws:kms" ||
		got["ansible_aws_ssm_bucket_sse_kms_key_id"] != "alias/browsers-converge-transfer" ||
		got["ansible_aws_ssm_plugin"] != plugin || len(got) != 4 {
		t.Errorf("reach aws-ssm's variables are %v", got)
	}
	// EVERY PASS NAMES THE SAME FILE: the converge, the idempotence proof, the render
	// and the probe.
	for _, inv := range f.playbookInvocations(t) {
		if !strings.Contains(inv, "@"+vars) {
			t.Errorf("a playbook pass did not name the transfer bucket's variables:\n%s", inv)
		}
	}
	// EACH CALL BY ITS OPERATION: the listing, the render, the probe, the converge and the
	// idempotence proof, each naming the file exactly once.
	var listing, render, probe, passes int
	for _, line := range strings.Split(calls, "\n") {
		if !strings.HasPrefix(line, "ansible ") && !strings.HasPrefix(line, "ansible-playbook ") {
			continue
		}
		if n := strings.Count(line, "-e @"+vars); n != 1 {
			t.Errorf("an Ansible call names the transfer bucket's variables %d times: %s", n, line)
		}
		switch {
		case strings.Contains(line, "--list-hosts"):
			listing++
		case strings.Contains(line, "-m debug"):
			render++
		case strings.Contains(line, "-m ansible.builtin.ping"):
			probe++
		case strings.HasPrefix(line, "ansible-playbook "):
			passes++
		}
	}
	// THE PROBE NAMES THE LISTED FLEET AS ONE PATTERN, the hosts the playbook will touch.
	for _, line := range strings.Split(calls, "\n") {
		if strings.Contains(line, "-m ansible.builtin.ping") && !strings.HasSuffix(line, " -m ansible.builtin.ping cp-1:node-a") {
			t.Errorf("the probe does not name exactly the listed hosts: %s", line)
		}
	}
	if listing != 1 || render != 1 || probe != 1 || passes != 2 {
		t.Errorf("the run made %d listings, %d renders, %d probes and %d passes, want 1, 1, 1 and 2:\n%s", listing, render, probe, passes, calls)
	}
}

// THE VERIFIED PLUGIN IS THE ONE THE CONNECTION RUNS: its path is in the variables every
// pass names, with or without the bucket's inputs, and a render naming no plugin, or
// another, is refused before any session.
func TestReachAWSSSMRunsTheVerifiedPluginAlone(t *testing.T) {
	t.Parallel()

	t.Run("its path in every run's variables", func(t *testing.T) {
		t.Parallel()
		f := newConvergeFixture(t)
		out, err := f.run(t, ssmRun(convergeRun{}))
		if err != nil {
			t.Fatalf("a reachable SSM fleet with the inventory's own bucket was refused: %v\n%s", err, out)
		}
		var got map[string]string
		if err := json.Unmarshal(readRecorded(t, filepath.Join(f.runnerTm, "billet-aws-ssm-vars.json")), &got); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(f.runnerTm, "billet-ssm-plugin", "usr", "local", "sessionmanagerplugin", "bin", "session-manager-plugin")
		if got["ansible_aws_ssm_plugin"] != want || len(got) != 1 {
			t.Errorf("the variables are %v, want the verified plugin %s alone", got, want)
		}
		vars := filepath.Join(f.runnerTm, "billet-aws-ssm-vars.json")
		for _, line := range strings.Split(string(readRecorded(t, f.calls)), "\n") {
			if (strings.HasPrefix(line, "ansible ") || strings.HasPrefix(line, "ansible-playbook ")) && strings.Count(line, "-e @"+vars) != 1 {
				t.Errorf("an Ansible call does not name the variables that pin the plugin: %s", line)
			}
		}
	})

	for name, tc := range map[string]struct {
		run  convergeRun
		want string
	}{
		"a render naming no plugin": {run: ssmRun(convergeRun{
			debug: ssmDebugLine("cp-1", nil) + "\n" + ssmDebugLine("node-a", map[string]string{"plugin": ""}) + "\n",
		}), want: "node-a cannot be reached over SSM as rendered: ansible_aws_ssm_plugin is not"},
		"a render naming the image's plugin": {run: ssmRun(convergeRun{
			debug: ssmDebugLine("cp-1", nil) + "\n" + ssmDebugLine("node-a", map[string]string{"plugin": "/usr/local/bin/session-manager-plugin"}) + "\n",
		}), want: "node-a cannot be reached over SSM as rendered: ansible_aws_ssm_plugin is not"},
		"no verified plugin": {run: ssmRun(convergeRun{noPlugin: true}), want: "reach aws-ssm runs no other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConvergeFixture(t)
			out, err := f.run(t, tc.run)
			if err == nil {
				t.Fatalf("%s was accepted:\n%s", name, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, out)
			}
			if strings.Contains(string(readRecorded(t, f.calls)), "ansible.builtin.ping") {
				t.Errorf("a run without the verified plugin opened a session")
			}
		})
	}
}

func TestReachAWSSSMRefusesAHostWithNoSession(t *testing.T) {
	t.Parallel()
	f := newConvergeFixture(t)

	out, err := f.run(t, ssmRun(convergeRun{
		ping: `cp-1 | SUCCESS => {"changed": false, "ping": "pong"}` + "\n" +
			`node-a | UNREACHABLE! => {"changed": false, "msg": "Failed to connect", "unreachable": true}` + "\n",
	}))
	if err == nil {
		t.Fatalf("a host with no SSM session was not refused:\n%s", out)
	}
	if !strings.Contains(out, "No SSM session to node-a") || strings.Contains(out, "No SSM session to cp-1") {
		t.Errorf("the refusal does not name the host with no session alone:\n%s", out)
	}
	if _, err := os.Stat(f.pbArgs); !os.IsNotExist(err) {
		t.Errorf("the playbook ran after a host could not be reached: %v", err)
	}
}

func TestReachAWSSSMRefusesAHostNotOnAnSSMConnection(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		fields map[string]string
		want   string
	}{
		"ssh":             {fields: map[string]string{"connection": "ssh"}, want: "ansible_connection"},
		"community name":  {fields: map[string]string{"connection": "community.aws.aws_ssm"}, want: "ansible_connection"},
		"no instance":     {fields: map[string]string{"instance": ""}, want: "ansible_aws_ssm_instance_id"},
		"a line after it": {fields: map[string]string{"instance": "i-0123456789abcdef0\n"}, want: "ansible_aws_ssm_instance_id"},
		"a region's line": {fields: map[string]string{"region": "us-west-2\n"}, want: "ansible_aws_ssm_region"},
		"not an instance": {fields: map[string]string{"instance": "i-xyz"}, want: "ansible_aws_ssm_instance_id"},
		"no region":       {fields: map[string]string{"region": ""}, want: "ansible_aws_ssm_region"},
		"no bucket":       {fields: map[string]string{"bucket": ""}, want: "ansible_aws_ssm_bucket_name"},
		"sse not kms":     {fields: map[string]string{"sse": "AES256"}, want: "ansible_aws_ssm_bucket_sse_mode"},
		"no kms key":      {fields: map[string]string{"kms": ""}, want: "ansible_aws_ssm_bucket_sse_kms_key_id"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConvergeFixture(t)
			out, err := f.run(t, ssmRun(convergeRun{
				debug: ssmDebugLine("cp-1", nil) + "\n" + ssmDebugLine("node-a", tc.fields) + "\n",
			}))
			if err == nil {
				t.Fatalf("a host whose %s is wrong was not refused:\n%s", tc.want, out)
			}
			if !strings.Contains(out, "node-a cannot be reached over SSM as rendered: "+tc.want+" is not") {
				t.Errorf("the refusal does not name node-a and %s:\n%s", tc.want, out)
			}
			if strings.Contains(string(readRecorded(t, f.calls)), "ansible.builtin.ping") {
				t.Errorf("a host refused by its render was still probed")
			}
		})
	}
}

func TestReachAWSSSMRefusesWhatOnlySSHUses(t *testing.T) {
	t.Parallel()

	pins := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(pins, []byte("10.0.0.1 ssh-ed25519 AAAA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		run  convergeRun
		want string
	}{
		"pins":                {run: ssmRun(convergeRun{knownHosts: pins}), want: "reach aws-ssm opens no SSH connection"},
		"a bucket alone":      {run: ssmRun(convergeRun{ssmBucket: "browsers-converge-transfer"}), want: "given together"},
		"a key alone":         {run: ssmRun(convergeRun{ssmKMS: "alias/k"}), want: "given together"},
		"a bucket without it": {run: convergeRun{ssmBucket: "b-1", ssmKMS: "alias/k"}, want: "are for reach aws-ssm"},
		"a bad bucket":        {run: ssmRun(convergeRun{ssmBucket: "Bad_Bucket", ssmKMS: "alias/k"}), want: "not an S3 bucket name"},
		"a bad key":           {run: ssmRun(convergeRun{ssmBucket: "b-1", ssmKMS: "key k"}), want: "not a KMS key id, alias or ARN"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConvergeFixture(t)
			out, err := f.run(t, tc.run)
			if err == nil {
				t.Fatalf("%s was accepted:\n%s", name, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, out)
			}
			if strings.Contains(string(readRecorded(t, f.calls)), "ansible-playbook -i") {
				t.Errorf("an Ansible pass ran after the refusal")
			}
		})
	}
}

// THE SSH PATH IS UNCHANGED: no session proof, the render's SSH fields judged, nc the
// probe.
func TestTheSSHPathNeverProvesBySession(t *testing.T) {
	t.Parallel()
	f := newConvergeFixture(t)

	out, err := f.run(t, convergeRun{})
	if err != nil {
		t.Fatalf("an ordinary run failed: %v\n%s", err, out)
	}
	calls := string(readRecorded(t, f.calls))
	if strings.Contains(calls, "ansible.builtin.ping") {
		t.Errorf("an SSH run proved reach by a session:\n%s", calls)
	}
	if strings.Count(calls, "nc -z -w 5 ") != 2 {
		t.Errorf("an SSH run did not probe each host with nc:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(f.runnerTm, "billet-aws-ssm-vars.json")); !os.IsNotExist(err) {
		t.Errorf("an SSH run wrote the transfer bucket's variables: %v", err)
	}
}

// THE GUARD'S RELEASE GOES THROUGH THE BUCKET THE CONVERGE USED.
func TestTheGuardIsReleasedThroughTheConvergesTransferBucket(t *testing.T) {
	t.Parallel()

	for name, vars := range map[string]bool{"with the bucket's variables": true, "without them": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConvergeFixture(t)
			if err := os.WriteFile(filepath.Join(f.runnerTm, "billet-guard-held"), []byte("gha-run-1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(f.runnerTm, "billet-aws-ssm-vars.json")
			if vars {
				if err := os.WriteFile(path, []byte(`{"ansible_aws_ssm_bucket_name":"b-1"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", filepath.Join("converge-fleet", "release-guard.sh"))
			cmd.Env = []string{
				"PATH=" + f.bin + ":" + os.Getenv("PATH"),
				"BILLET_REAL_PYTHON3=" + realPython3(t),
				"HOME=" + f.home,
				"RUNNER_TEMP=" + f.runnerTm,
				"BILLET_FAKE_CALLS=" + f.calls,
				"BILLET_FAKE_PB_ARGS=" + f.pbArgs,
				"BILLET_FAKE_PB_ENV=" + f.pbEnv,
				"BILLET_FAKE_PASS=" + filepath.Join(f.dir, "pass"),
				"BILLET_FAKE_RECAP_1=/dev/null",
				"BILLET_FAKE_RECAP_2=/dev/null",
				"BILLET_INVENTORY=inventory.yml",
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the release failed: %v\n%s", err, out)
			}
			args := string(readRecorded(t, f.pbArgs))
			if got := strings.Contains(args, "@"+path); got != vars {
				t.Errorf("the release names the transfer bucket's variables: %v, want %v:\n%s", got, vars, args)
			}
			if !strings.Contains(args, "billet_dev.billet.release_guard") {
				t.Errorf("the release did not run the release playbook:\n%s", args)
			}
		})
	}
}

// installFixture is the installer's world: a copy of the action whose pins name a fake
// package's digest, the venv's tools as recorders, and fakes for what fetches, verifies
// and unpacks the plugin.
type installFixture struct {
	dir, action, runnerTm, calls, ghPath string
}

const (
	fakeSigner = "7959637124CE093AD501D47A2C4D4AFF6F6757EE"
	fakeDeb    = "A FAKE SESSION MANAGER PLUGIN PACKAGE"
)

func newInstallFixture(t *testing.T) *installFixture {
	t.Helper()
	dir := t.TempDir()
	f := &installFixture{
		dir:      dir,
		action:   filepath.Join(dir, "checkout", "actions", "converge-fleet"),
		runnerTm: filepath.Join(dir, "runner-temp"),
		calls:    filepath.Join(dir, "calls"),
		ghPath:   filepath.Join(dir, "github-path"),
	}
	tests := filepath.Join(dir, "checkout", "ansible_collections", "billet_dev", "billet", "tests")
	for _, d := range []string{f.action, tests, filepath.Join(dir, "bin"), filepath.Join(f.runnerTm, "billet-ansible", "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := actionDir(t)
	for _, name := range []string{"install-aws-ssm.sh", "session-manager-plugin.asc"} {
		body, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := forkSafeWriteFile(filepath.Join(f.action, name), body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"install-collection.sh", "collections.pins"} {
		if err := forkSafeWriteFile(filepath.Join(tests, name),
			readRecorded(t, filepath.Join(filepath.Dir(collectionPins), name)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256([]byte(fakeDeb))
	f.pins(t, hex.EncodeToString(sum[:]))
	if err := os.WriteFile(f.ghPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recorder := "#!/bin/sh\nprintf '%s %s\\n' \"$(basename \"$0\")\" \"$*\" >>\"$BILLET_FAKE_CALLS\"\nexit 0\n"
	venv := filepath.Join(f.runnerTm, "billet-ansible", "bin")
	if err := forkSafeWriteFile(filepath.Join(venv, "python"), []byte(recorder), 0o755); err != nil {
		t.Fatal(err)
	}
	galaxy := readRecorded(t, fakeCollectionTools(t, filepath.Join(dir, "bin")))
	if err := forkSafeWriteFile(filepath.Join(venv, "ansible-galaxy"), galaxy, 0o755); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"uname": "#!/bin/sh\necho \"${BILLET_FAKE_ARCH:-x86_64}\"\n",
		"curl": `#!/bin/sh
printf 'curl %s\n' "$*" >>"$BILLET_FAKE_CALLS"
out=""; url=""; prev=""
for a in "$@"; do [ "$prev" = "-o" ] && out=$a; url=$a; prev=$a; done
case "$url" in
  *.deb.sig) printf '%s' "${BILLET_FAKE_SIG:-GOOD SIG}" >"$out" ;;
  *.deb) printf '%s' "${BILLET_FAKE_DEB:-` + fakeDeb + `}" >"$out" ;;
  *) exit 22 ;;
esac
`,
		"gpg": `#!/bin/sh
printf 'gpg %s\n' "$*" >>"$BILLET_FAKE_CALLS"
case " $* " in
  *" --import "*) exit 0 ;;
  *" --list-keys "*) printf 'pub:-:256:19:2C4D4AFF6F6757EE:1737560387:::-:::scSC:::::nistp256:::0:\nfpr:::::::::%s:\n' "${BILLET_FAKE_KEY_FPR:-` + fakeSigner + `}"; exit 0 ;;
  *" --verify "*)
    sig=""; for a in "$@"; do case "$a" in *.sig) sig=$a ;; esac; done
    if [ "$(cat "$sig")" = "GOOD SIG" ]; then
      echo "[GNUPG:] ${BILLET_FAKE_SIG_STATUS:-GOODSIG} 2C4D4AFF6F6757EE AWS SSM Session Manager"
      echo "[GNUPG:] VALIDSIG ${BILLET_FAKE_SIGNED_BY:-` + fakeSigner + `} 2026-12-11 1796985332 0 4 0 19 8 00 ${BILLET_FAKE_SIGNED_BY:-` + fakeSigner + `}"
      exit 0
    fi
    echo "[GNUPG:] BADSIG 2C4D4AFF6F6757EE AWS SSM Session Manager"; exit 1 ;;
esac
exit 2
`,
		"dpkg-deb": `#!/bin/sh
printf 'dpkg-deb %s\n' "$*" >>"$BILLET_FAKE_CALLS"
mkdir -p "$3/usr/local/sessionmanagerplugin/bin"
printf '#!/bin/sh\necho %s\n' "${BILLET_FAKE_PLUGIN_SAYS:-1.2.936.0}" >"$3/usr/local/sessionmanagerplugin/bin/session-manager-plugin"
chmod +x "$3/usr/local/sessionmanagerplugin/bin/session-manager-plugin"
`,
		"sleep": "#!/bin/sh\nexit 0\n",
	}
	for name, body := range fakes {
		if err := forkSafeWriteFile(filepath.Join(dir, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *installFixture) pins(t *testing.T, amd64 string) {
	t.Helper()
	body := "# test pins\nboto3=1.45.5\nbotocore=1.45.5\nsession_manager_plugin=1.2.936.0\n" +
		"session_manager_plugin_signer=" + fakeSigner + "\n" +
		"session_manager_plugin_sha256_amd64=" + amd64 + "\n" +
		"session_manager_plugin_sha256_arm64=" + strings.Repeat("0", 64) + "\n"
	if err := os.WriteFile(filepath.Join(f.action, "aws-ssm.pins"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *installFixture) run(t *testing.T, env ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(f.action, "install-aws-ssm.sh"))
	cmd.Env = append([]string{
		"PATH=" + filepath.Join(f.dir, "bin") + ":" + os.Getenv("PATH"),
		"RUNNER_TEMP=" + f.runnerTm,
		"GITHUB_PATH=" + f.ghPath,
		"BILLET_FAKE_CALLS=" + f.calls,
	}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestTheInstallerKeepsOnlyAVerifiedPinnedPlugin(t *testing.T) {
	t.Parallel()
	f := newInstallFixture(t)

	out, err := f.run(t)
	if err != nil {
		t.Fatalf("a verified plugin was refused: %v\n%s", err, out)
	}
	bin := filepath.Join(f.runnerTm, "billet-ssm-plugin", "usr", "local", "sessionmanagerplugin", "bin")
	if got := strings.TrimSpace(string(readRecorded(t, f.ghPath))); got != bin {
		t.Errorf("GITHUB_PATH holds %q, want the unpacked plugin's directory %q", got, bin)
	}
	calls := string(readRecorded(t, f.calls))
	for _, want := range []string{
		"python -m pip install --disable-pip-version-check --quiet boto3==1.45.5 botocore==1.45.5",
		"https://s3.amazonaws.com/session-manager-downloads/plugin/1.2.936.0/ubuntu_64bit/session-manager-plugin.deb",
		"https://s3.amazonaws.com/session-manager-downloads/plugin/1.2.936.0/ubuntu_64bit/session-manager-plugin.deb.sig",
		"--status-fd 1 --verify",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("the installer did not run %q:\n%s", want, calls)
		}
	}
	wantCollectionInstalled(t, calls, "amazon.aws", filepath.Join(f.runnerTm, "billet-collections"))
	if _, err := os.Stat(filepath.Join(f.runnerTm, "billet-ssm-plugin-stage")); !os.IsNotExist(err) {
		t.Errorf("the staging directory, its keyring with it, outlived the install: %v", err)
	}
}

func TestTheInstallerFetchesTheArm64PackageOnArm64(t *testing.T) {
	t.Parallel()
	f := newInstallFixture(t)
	sum := sha256.Sum256([]byte(fakeDeb))
	body := strings.Replace(string(readRecorded(t, filepath.Join(f.action, "aws-ssm.pins"))),
		"session_manager_plugin_sha256_arm64="+strings.Repeat("0", 64), "session_manager_plugin_sha256_arm64="+hex.EncodeToString(sum[:]), 1)
	if err := os.WriteFile(filepath.Join(f.action, "aws-ssm.pins"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := f.run(t, "BILLET_FAKE_ARCH=aarch64")
	if err != nil {
		t.Fatalf("an arm64 runner was refused: %v\n%s", err, out)
	}
	if !strings.Contains(string(readRecorded(t, f.calls)), "/plugin/1.2.936.0/ubuntu_arm64/session-manager-plugin.deb") {
		t.Errorf("an arm64 runner did not fetch the arm64 package")
	}
}

func TestTheInstallerRefusesAPluginItCannotVerify(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"a bad signature":           {env: []string{"BILLET_FAKE_SIG=FORGED"}, want: "is not signed by AWS's key"},
		"another signer":            {env: []string{"BILLET_FAKE_SIGNED_BY=" + strings.Repeat("A", 40)}, want: "is not signed by AWS's key"},
		"a key expired":             {env: []string{"BILLET_FAKE_SIG_STATUS=EXPKEYSIG"}, want: "is not signed by AWS's key"},
		"a key revoked":             {env: []string{"BILLET_FAKE_SIG_STATUS=REVKEYSIG"}, want: "is not signed by AWS's key"},
		"another key in the file":   {env: []string{"BILLET_FAKE_KEY_FPR=" + strings.Repeat("B", 40)}, want: "is not exactly the key"},
		"another package":           {env: []string{"BILLET_FAKE_DEB=SOMETHING ELSE"}, want: "has sha256"},
		"another version unpacked":  {env: []string{"BILLET_FAKE_PLUGIN_SAYS=1.2.900.0"}, want: "answers version '1.2.900.0'"},
		"an architecture it lacks":  {env: []string{"BILLET_FAKE_ARCH=riscv64"}, want: "for amd64 or arm64 Linux"},
		"an arm64 digest unmatched": {env: []string{"BILLET_FAKE_ARCH=aarch64"}, want: "has sha256"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newInstallFixture(t)
			out, err := f.run(t, tc.env...)
			if err == nil {
				t.Fatalf("%s was installed:\n%s", name, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, out)
			}
			if got := strings.TrimSpace(string(readRecorded(t, f.ghPath))); got != "" {
				t.Errorf("a refused plugin reached GITHUB_PATH: %q", got)
			}
		})
	}
}

func TestTheInstallerRefusesPinsItCannotRead(t *testing.T) {
	t.Parallel()

	whole := "boto3=1.45.5\nbotocore=1.45.5\nsession_manager_plugin=1.2.936.0\nsession_manager_plugin_signer=" + fakeSigner + "\nsession_manager_plugin_sha256_amd64=" + strings.Repeat("0", 64) + "\nsession_manager_plugin_sha256_arm64=" + strings.Repeat("0", 64) + "\n"
	for name, tc := range map[string]struct{ body, want string }{
		"a malformed line": {body: whole + "boto3 1.45.5\n", want: "line 7 is not name=value"},
		"a name twice":     {body: whole + "boto3=1.45.4\n", want: "names boto3 twice"},
		"a pin missing":    {body: strings.Replace(whole, "botocore=1.45.5\n", "", 1), want: "names no botocore"},
		"a name it lacks":  {body: whole + "aiobotocore=2.23.0\n", want: "line 7 names aiobotocore, which is not a pin"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newInstallFixture(t)
			if err := os.WriteFile(filepath.Join(f.action, "aws-ssm.pins"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := f.run(t)
			if err == nil || !strings.Contains(out, "aws-ssm.pins "+tc.want) {
				t.Fatalf("pins with %s were accepted or refused without saying %q: %v\n%s", name, tc.want, err, out)
			}
			if _, statErr := os.Stat(f.calls); !os.IsNotExist(statErr) {
				t.Errorf("the installer ran something before its pins were read: %s", readRecorded(t, f.calls))
			}
		})
	}
}

// THE PINS THE ACTION SHIPS ARE WHOLE: every name the installer needs, digests of 64 hex
// digits, and the key file's one key is the signer the pins name.
func TestTheShippedPinsAreWhole(t *testing.T) {
	t.Parallel()
	body := string(readRecorded(t, filepath.Join(actionDir(t), "aws-ssm.pins")))
	got := map[string]string{}
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("a pin line is not name=value: %q", line)
		}
		got[name] = value
	}
	want := []string{"boto3", "botocore", "session_manager_plugin", "session_manager_plugin_signer",
		"session_manager_plugin_sha256_amd64", "session_manager_plugin_sha256_arm64"}
	if len(got) != len(want) {
		t.Errorf("the shipped pins name %d values, want exactly %v: %v", len(got), want, got)
	}
	for _, name := range want {
		if got[name] == "" {
			t.Errorf("the shipped pins name no %s", name)
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		d := got["session_manager_plugin_sha256_"+arch]
		if _, err := hex.DecodeString(d); err != nil || len(d) != 64 {
			t.Errorf("the %s digest is %q, not 64 hex digits", arch, d)
		}
	}
	if got["session_manager_plugin_signer"] != fakeSigner {
		t.Errorf("the signer is %q, want AWS's published %s", got["session_manager_plugin_signer"], fakeSigner)
	}
	key := string(readRecorded(t, filepath.Join(actionDir(t), "session-manager-plugin.asc")))
	if !strings.HasPrefix(key, "-----BEGIN PGP PUBLIC KEY BLOCK-----") || strings.Count(key, "BEGIN PGP") != 1 {
		t.Errorf("session-manager-plugin.asc is not one armoured public key")
	}
}
