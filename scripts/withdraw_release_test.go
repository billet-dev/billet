package scripts_test

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/billet-dev/billet/internal/releasesource"
)

const (
	withdrawnRelease = "v0.92.0"
	earlierRelease   = "v0.91.0"
	oldestRelease    = "v0.90.0"
	withdrawReason   = "launches fail on hosts with one disk"
)

// withdrawal is a clone and its remote, whose stable channel names v0.92.0.
type withdrawal struct {
	repo, remote, tools, calls string
}

// newWithdrawal builds one with the tools the script reaches the world through:
// GitHub's answers and cosign are fakes that record their calls, git is real.
func newWithdrawal(t *testing.T) withdrawal {
	t.Helper()

	f := withdrawal{repo: newRepo(t), remote: t.TempDir(), tools: t.TempDir()}
	f.calls = filepath.Join(f.tools, "calls")

	commit(t, f.repo, "before the release")
	commit(t, f.repo, "a release")

	for _, tag := range []string{oldestRelease, earlierRelease, "v0.91.1", withdrawnRelease, "v0"} {
		fixtureGit(t, f.repo, "tag", "-a", tag, "-m", tag)
	}

	fixtureGit(t, f.remote, "init", "--quiet", "--bare", "--template=")
	fixtureGit(t, f.repo, "remote", "add", "origin", f.remote)
	fixtureGit(t, f.repo, "push", "--quiet", "origin", "main", "--tags")
	f.publish(t, withdrawnRelease, "")

	if err := os.WriteFile(filepath.Join(f.tools, "manifest"), publishedManifest(t), 0o600); err != nil {
		t.Fatalf("write the manifest: %v", err)
	}

	writeExecutable(t, filepath.Join(f.tools, "timeout"), "#!/bin/sh\nshift 2\nexec \"$@\"\n")
	writeExecutable(t, filepath.Join(f.tools, "cosign"), `#!/bin/sh
printf 'cosign %s\n' "$*" >> "$CALLS"
case "$1" in
sign-blob) shift; [ -z "${ON_SIGN:-}" ] || sh -c "$ON_SIGN" || exit 1; while [ $# -gt 0 ]; do [ "$1" != --bundle ] || bundle=$2; last=$1; shift; done
	printf 'signs %s\n' "$(sha256sum < "$last")" > "$bundle" ;;
verify-blob)
	bundle=
	for a in "$@"; do [ "$last" != --bundle ] || bundle=$a; last=$a; done
	[ "$(cat "$bundle")" = "signs $(sha256sum < "$last")" ] || exit 1
	case "$*" in *"--certificate-oidc-issuer https://token.actions.githubusercontent.com "*) ;; *) exit 1 ;; esac
	case "$*" in
	*--certificate-identity-regexp*--certificate-github-workflow-repository\ acme/billet\ *) [ "${REFUSE_MANIFEST:-}" != yes ] ;;
	*--certificate-identity-regexp*) exit 1 ;;
	*) [ "${REFUSE_SIGNATURE:-}" != yes ] ;;
	esac ;;
esac
`)
	writeExecutable(t, filepath.Join(f.tools, "gh"), `#!/bin/sh
printf 'gh %s\n' "$*" >> "$CALLS"
case "$1 $2" in
"release view")
	case "$*" in
	*--jq*) printf 'true\n' ;;
	*) printf '%s\n' "${RELEASE_STATE:-{\"isImmutable\":true,\"isPrerelease\":false,\"isDraft\":false\}}" ;;
	esac ;;
"api repos/acme/billet/environments/release-withdrawal")
	[ -z "${ENVIRONMENT_ERROR:-}" ] || { printf 'gh: %s\n' "$ENVIRONMENT_ERROR" >&2; exit 1; }
	printf '%s\n' "${ENVIRONMENT:-{\"protection_rules\":[{\"type\":\"required_reviewers\",\"reviewers\":[{\"type\":\"User\"\}]\}]\}}" ;;
"api repos/acme/billet/actions/runs/77/approvals")
	[ -z "${APPROVALS_ERROR:-}" ] || { printf 'gh: %s\n' "$APPROVALS_ERROR" >&2; exit 1; }
	printf '%s\n' "${APPROVALS:-[{\"state\":\"approved\",\"user\":{\"type\":\"User\"\},\"environments\":[{\"name\":\"release-withdrawal\"\}]\}]}" ;;
"api --paginate") printf '[{"attestations":[{"initiator":"github","bundle_url":"https://attestations.example/a"}]}]\n' ;;
"release edit") [ "${REFUSE_LATEST:-}" != yes ] || exit 1; [ -z "${ON_LATEST:-}" ] || [ "$3" != "${LATEST_OF:-v0.91.0}" ] || sh -c "$ON_LATEST" ;;
"release verify") printf '{"verificationResult":{"statement":{"predicate":{"tag":"%s"}}}}\n' "${ATTESTED:-$3}" ;;
"release download")
	[ "${REFUSE_DOWNLOAD:-}" != yes ] || exit 1
	tag=$3 patterns=
	while [ $# -gt 1 ]; do
		case "$1" in --dir) dir=$2 ;; --pattern) patterns="$patterns $2 " ;; esac
		shift
	done
	case "$patterns" in *" release-manifest.json "*)
		if [ -n "${MANIFEST:-}" ]; then printf '%s\n' "$MANIFEST"; else sed "s/v9\\.9\\.9/$tag/" "$FIXTURE"; fi > "$dir/release-manifest.json" ;;
	esac
	case "$patterns" in *" release-manifest.sigstore.json "*) printf 'signs %s\n' "$(sha256sum < "$dir/release-manifest.json")" > "$dir/release-manifest.sigstore.json" ;; esac ;;
*) exit 9 ;;
esac
`)

	return f
}

// publishedManifest is a manifest a deployment takes, of a release v9.9.9.
func publishedManifest(t *testing.T) []byte {
	t.Helper()

	body, err := (&releasesource.Manifest{Schema: releasesource.SchemaVersion, Version: "v9.9.9",
		Commit: strings.Repeat("a", 40), BuiltAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Wire: releasesource.Range{Min: 25, Max: 90}, LedgerSchema: 10, GuestContract: "4", Actions: "v0.93.0",
		Artifacts: []releasesource.Artifact{{Name: "billet_linux_amd64.tar.gz", OS: "linux", Arch: "amd64",
			Kind: releasesource.KindArchive, Size: 1, SHA256: strings.Repeat("b", 64)}}}).Marshal()
	if err != nil {
		t.Fatalf("render the manifest: %v", err)
	}

	return body
}

// publish puts a statement naming tag on the remote's channel branch, with the
// record of withdrawals given, and returns the branch's commit.
func (f withdrawal) publish(t *testing.T, tag, withdrawn string) string {
	t.Helper()

	return f.publishAt(t, tag, withdrawn, time.Now())
}

func (f withdrawal) publishAt(t *testing.T, tag, withdrawn string, at time.Time) string {
	t.Helper()

	statement, err := releasesource.NewChannelStatement(releasesource.ChannelStable, tag,
		strings.Repeat("a", 64), at)
	if err != nil {
		t.Fatalf("build the channel statement: %v", err)
	}

	body, err := statement.Marshal()
	if err != nil {
		t.Fatalf("render the channel statement: %v", err)
	}

	files := map[string]string{"stable.json": string(body), "stable.sigstore.json": signs(string(body))}

	if withdrawn != "" {
		files["withdrawn.tsv"] = withdrawn
	}

	return f.put(t, files)
}

// signs is the bundle the fake cosign makes for body, and takes for nothing else.
func signs(body string) string {
	sum := sha256.Sum256([]byte(body))

	return "signs " + hex.EncodeToString(sum[:]) + "  -\n"
}

// put makes the remote's channel branch one commit of files, and returns it.
func (f withdrawal) put(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := newRepo(t)

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	fixtureGit(t, dir, "add", "-A")
	commit(t, dir, "the channel")
	fixtureGit(t, dir, "push", "--quiet", "--force", f.remote, "HEAD:refs/heads/release-channel")

	return f.tip(t)
}

func (f withdrawal) tip(t *testing.T) string {
	t.Helper()

	return strings.TrimSpace(gitOutput(t, f.remote, "rev-parse", "refs/heads/release-channel"))
}

func (f withdrawal) run(t *testing.T, script string, env ...string) (string, error) {
	t.Helper()

	path, err := filepath.Abs(script)
	if err != nil {
		t.Fatalf("absolute script path: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), path)
	cmd.Dir = f.repo

	for _, kv := range fixtureGitEnv() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "GITHUB_") && !strings.HasPrefix(name, "BILLET_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	cmd.Env = append(append(cmd.Env, "GITHUB_REPOSITORY=acme/billet",
		"GITHUB_REF=refs/heads/main", "GITHUB_RUN_ID=77", "GITHUB_RUN_ATTEMPT=1", "CALLS="+f.calls, "FIXTURE="+filepath.Join(f.tools, "manifest"),
		"PATH="+f.tools+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()

	return string(out), err
}

func (f withdrawal) withdraw(t *testing.T, env ...string) (string, error) {
	t.Helper()

	return f.run(t, "withdraw-release.sh", append([]string{"BAD=" + withdrawnRelease,
		"GOOD=" + earlierRelease, "REASON=" + withdrawReason}, env...)...)
}

func (f withdrawal) token(t *testing.T) string {
	t.Helper()

	said := sha256.Sum256([]byte(withdrawReason + "\nv0.91.1\n" + withdrawnRelease + "\n"))

	return withdrawnRelease + "->" + earlierRelease + "@" + f.tip(t) + "+" + hex.EncodeToString(said[:])[:12]
}

// THE WHOLE WITHDRAWAL: a preview that changes nothing, then the channel moved to
// a statement a deployment's own reader accepts, and nothing else moved.
func TestAWithdrawalMovesTheChannelBackAndNothingElse(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	// A FIX ALREADY TAGGED is newer than the bad release, and must stay out of the record.
	fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")
	before := f.tip(t)
	refs := gitOutput(t, f.remote, "for-each-ref", "refs/tags", "refs/heads/main")
	output := filepath.Join(t.TempDir(), "output")

	preview, err := f.withdraw(t, "GITHUB_OUTPUT="+output, "WITHDRAW=yes")
	if err != nil {
		t.Fatalf("the preview failed: %v\n%s", err, preview)
	}

	for _, want := range []string{withdrawReason, f.token(t), "also withdraws every release between them: v0.91.1",
		"billet rollout abort --reason withdrawn`", "Nothing has been changed"} {
		if !strings.Contains(preview, want) {
			t.Errorf("the preview does not say %q:\n%s", want, preview)
		}
	}

	if f.tip(t) != before {
		t.Fatal("the preview moved the channel")
	}

	// THE PREVIEW'S JOB, CONFIRMED, still changes nothing: only release.yml's does.
	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "GITHUB_OUTPUT="+output); err != nil {
		t.Fatalf("the confirmed preview failed: %v\n%s", err, out)
	}

	if f.tip(t) != before {
		t.Fatal("the preview's job moved the channel")
	}

	answers, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("read the step's output: %v", err)
	}

	if string(answers) != "confirmed=false\nconfirmed=true\n" {
		t.Fatalf("the two previews answered %q", answers)
	}

	out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes")
	if err != nil {
		t.Fatalf("the withdrawal failed: %v\n%s", err, out)
	}

	body := gitOutput(t, f.remote, "show", "release-channel:stable.json")

	statement, err := releasesource.ParseChannel([]byte(body), releasesource.ChannelStable, time.Now())
	if err != nil {
		t.Fatalf("a deployment refuses the statement: %v", err)
	}

	digest := sha256.Sum256(bytes.ReplaceAll(publishedManifest(t), []byte("v9.9.9"), []byte(earlierRelease)))
	if statement.Tag != earlierRelease || statement.ManifestSHA256 != hex.EncodeToString(digest[:]) {
		t.Errorf("the channel names %s with %s", statement.Tag, statement.ManifestSHA256)
	}

	if got := gitOutput(t, f.remote, "show", "release-channel:stable.sigstore.json"); got != signs(body) {
		t.Errorf("the statement's signature did not move with it: %q", got)
	}

	if parent := strings.TrimSpace(gitOutput(t, f.remote, "rev-parse", "release-channel^")); parent != before {
		t.Errorf("the channel's history was replaced: parent %s, want %s", parent, before)
	}

	if after := gitOutput(t, f.remote, "for-each-ref", "refs/tags", "refs/heads/main"); after != refs {
		t.Errorf("a tag or main moved:\n%s\nwas\n%s", after, refs)
	}

	calls, err := os.ReadFile(f.calls)
	if err != nil {
		t.Fatalf("read the calls: %v", err)
	}

	if !strings.Contains(string(calls), "--certificate-identity "+
		"https://github.com/acme/billet/.github/workflows/release.yml@refs/heads/main ") {
		t.Errorf("the signature was not held to the identity deployments accept:\n%s", calls)
	}

	if !strings.Contains(string(calls), "gh release edit "+earlierRelease+" --repo acme/billet --latest\n") {
		t.Errorf("GitHub's latest release was not moved back:\n%s", calls)
	}

	// AND NEITHER RELEASE COMES BACK when its release job runs again.
	for _, tag := range []string{withdrawnRelease, "v0.91.1"} {
		if !strings.Contains(gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv"),
			"stable\t"+tag+"\t"+earlierRelease+"\t") {
			t.Errorf("%s was not recorded as withdrawn", tag)
		}
	}

	if strings.Contains(gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv"), "v0.92.1") {
		t.Error("a release newer than the withdrawn one was withdrawn with it")
	}

	fixtureGit(t, f.repo, "tag", "-d", "v0.92.1")

	moved := f.tip(t)

	again, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG="+withdrawnRelease)
	if err == nil || !strings.Contains(again, "never names it again") {
		t.Errorf("the withdrawn release's job was not refused: %v\n%s", err, again)
	}

	if f.tip(t) != moved {
		t.Error("the withdrawn release was put back on the channel")
	}
}

// A RUN THAT STOPS BETWEEN THE TWO POINTERS says the channel moved, and the next one
// finishes it, recording the withdrawal once.
func TestAWithdrawalThatStoppedHalfwayIsFinishedByTheNext(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	before := f.tip(t)

	out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes", "REFUSE_LATEST=yes")
	if err == nil || !strings.Contains(out, "stable named "+earlierRelease+", but GitHub may still show another") ||
		strings.Contains(out, "**Done.**") {
		t.Fatalf("a latest release that did not move: %v\n%s", err, out)
	}

	if f.tip(t) == before {
		t.Fatal("the channel did not move first")
	}

	record := gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv")

	if err := os.Remove(f.calls); err != nil {
		t.Fatalf("forget the calls: %v", err)
	}

	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
		t.Fatalf("the second run failed: %v\n%s", err, out)
	}

	calls, err := os.ReadFile(f.calls)
	if err != nil || !strings.Contains(string(calls), "gh release edit "+earlierRelease+" ") {
		t.Errorf("the second run did not finish it: %v\n%s", err, calls)
	}

	if now := gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv"); now != record {
		t.Errorf("the withdrawal was recorded twice:\n%s\nwas\n%s", now, record)
	}
}

// THE SAME WITHDRAWAL AGAIN RENEWS ITS STATEMENT, records nothing new, and still asks
// for a confirmation of its own.
func TestAWithdrawalRunAgainRenewsTheStatement(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	first := f.token(t)

	if out, err := f.withdraw(t, "CONFIRM="+first, "WITHDRAW=yes"); err != nil {
		t.Fatalf("the withdrawal failed: %v\n%s", err, out)
	}

	withdrawn := f.tip(t)
	record := gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv")
	expires := func() time.Time {
		t.Helper()

		statement, err := releasesource.ParseChannel([]byte(gitOutput(t, f.remote, "show",
			"release-channel:stable.json")), releasesource.ChannelStable, time.Now())
		if err != nil || statement.Tag != earlierRelease {
			t.Fatalf("the channel's statement is %+v, %v", statement, err)
		}

		return statement.ExpiresAt
	}
	before := expires()

	if out, err := f.withdraw(t, "CONFIRM="+first, "WITHDRAW=yes"); err == nil ||
		!strings.Contains(out, "preview it again") {
		t.Fatalf("the first confirmation renewed it: %v\n%s", err, out)
	}

	preview, err := f.withdraw(t)
	if err != nil || !strings.Contains(preview, "Renew the withdrawal of "+withdrawnRelease) ||
		!strings.Contains(preview, "as the latest release if it does not yet") || strings.Contains(preview, "cannot be undone") || f.tip(t) != withdrawn {
		t.Fatalf("the renewal's preview: %v\n%s", err, preview)
	}

	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
		t.Fatalf("the renewal failed: %v\n%s", err, out)
	}

	if parent := strings.TrimSpace(gitOutput(t, f.remote, "rev-parse", "release-channel^")); parent != withdrawn {
		t.Errorf("the renewal follows %s, want %s", parent, withdrawn)
	}

	if after := expires(); !after.After(before) {
		t.Errorf("the statement ends at %s, no later than %s", after, before)
	}

	if now := gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv"); now != record {
		t.Errorf("the renewal was recorded as a withdrawal:\n%s\nwas\n%s", now, record)
	}

	if subject := gitOutput(t, f.remote, "log", "-1", "--format=%s", "release-channel"); !strings.Contains(subject,
		"renewing the withdrawal of "+withdrawnRelease) {
		t.Errorf("its commit says %q", subject)
	}
}

// ONLY WHAT WAS RECORDED IS RENEWED: a channel naming the good release for any other
// reason is not a withdrawal of this bad one.
func TestAWithdrawalThatWasNeverMadeIsNotRenewed(t *testing.T) {
	t.Parallel()

	for name, record := range map[string]string{
		"no record":            "",
		"from another release": "stable\tv0.91.1\t" + earlierRelease + "\t2026-12-24\twhy\n",
		"to another release":   "stable\t" + withdrawnRelease + "\t" + oldestRelease + "\t2026-12-24\twhy\n",
		"of another channel":   "candidate\t" + withdrawnRelease + "\t" + earlierRelease + "\t2026-12-24\twhy\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			before := f.publish(t, earlierRelease, record)

			out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes")
			if err == nil || !strings.Contains(out, "nothing to withdraw") || f.tip(t) != before {
				t.Errorf("err = %v, want a refusal:\n%s", err, out)
			}
		})
	}
}

// NOT AVAILABLE YET IN BILLET'S OWN REPOSITORY: neither the preview nor the signing job goes
// on there, confirmed and approved or not, and nothing is asked of GitHub or signed.
func TestNoReleaseOfBilletsIsWithdrawnYet(t *testing.T) {
	t.Parallel()

	for _, repo := range []string{"billet-dev/billet", "Billet-Dev/Billet"} {
		f := newWithdrawal(t)
		before := f.tip(t)

		for _, env := range [][]string{nil, {"CONFIRM=" + f.token(t)}, {"CONFIRM=" + f.token(t), "WITHDRAW=yes"}} {
			out, err := f.withdraw(t, append(env, "GITHUB_REPOSITORY="+repo)...)
			if err == nil || out != "withdraw-release: withdrawing a release isn't available yet (#2611)\n" {
				t.Errorf("%s %v: err = %v, want only that it is not available yet:\n%s", repo, env, err, out)
			}
		}

		if f.tip(t) != before {
			t.Errorf("%s: the channel moved", repo)
		}

		if calls, err := os.ReadFile(f.calls); err == nil && len(calls) > 0 {
			t.Errorf("%s: it asked something first:\n%s", repo, calls)
		}
	}
}

// EVERY REFUSAL LEAVES THE CHANNEL WHERE IT WAS, whichever half asked.
func TestAWithdrawalIsRefusedUnlessEverythingAboutItHolds(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"another branch", []string{"GITHUB_REF=refs/heads/try"}, "run this from main"},
		{"no reason", []string{"REASON=  "}, "say why"},
		{"a reason of two lines", []string{"REASON=one\ntwo"}, "one line"},
		{"a reason with markup", []string{"REASON=see `this`"}, "one line"},
		{"a reason with a tab", []string{"REASON=a\tb"}, "one line"},
		{"not a release", []string{"GOOD=v0"}, "not a release tag"},
		{"a newer release", []string{"BAD=" + earlierRelease, "GOOD=" + withdrawnRelease}, "is not older than"},
		{"the same release", []string{"GOOD=" + withdrawnRelease}, "is not older than"},
		{"an unknown release", []string{"GOOD=v0.80.0"}, "is not a tag"},
		{"a release the channel does not name", []string{"BAD=v0.91.1"}, "names v0.92.0, not v0.91.1"},
		{"another channel", []string{"BILLET_CHANNEL=candidate"}, "has no candidate channel"},
		{"a release that is not immutable",
			[]string{`RELEASE_STATE={"isImmutable":false,"isPrerelease":false,"isDraft":false}`},
			"not a published, immutable release"},
		{"a prerelease",
			[]string{`RELEASE_STATE={"isImmutable":true,"isPrerelease":true,"isDraft":false}`},
			"not a published, immutable release"},
		{"a draft",
			[]string{`RELEASE_STATE={"isImmutable":true,"isPrerelease":false,"isDraft":true}`},
			"not a published, immutable release"},
		{"a draft or not, unsaid", []string{`RELEASE_STATE={"isImmutable":true,"isPrerelease":false}`},
			"not a published, immutable release"},
		{"a state GitHub left unsaid", []string{`RELEASE_STATE={"isImmutable":true,"isDraft":false}`},
			"not a published, immutable release"},
		{"a state that is no answer", []string{`RELEASE_STATE={"isImmutable":"no","isPrerelease":false,"isDraft":false}`},
			"not a published, immutable release"},
		{"an attestation of another release", []string{"ATTESTED=v0.1.0"}, "names v0.1.0"},
		{"a signature deployments would refuse", []string{"REFUSE_SIGNATURE=yes"}, ""},
		{"a confirmation of another commit",
			[]string{"CONFIRM=v0.92.0->v0.91.0@" + strings.Repeat("0", 40)}, "preview it again"},
		{"another reason than the one previewed", []string{"REASON=something else"}, "preview it again"},
		{"nobody's approval", []string{"APPROVALS=[]"}, "GitHub records no person approving this run"},
		{"a rejection", []string{`APPROVALS=[{"state":"rejected","user":{"type":"User"},` +
			`"environments":[{"name":"release-withdrawal"}]}]`}, "GitHub records no person approving this run"},
		{"an approval of another environment", []string{`APPROVALS=[{"state":"approved","user":{"type":"User"},` +
			`"environments":[{"name":"npm"}]}]`}, "GitHub records no person approving this run"},
		{"an approval beside a rejection", []string{`APPROVALS=[{"state":"approved","user":{"type":"User"},` +
			`"environments":[{"name":"release-withdrawal"}]},{"state":"rejected","user":{"type":"User"},` +
			`"environments":[{"name":"release-withdrawal"}]}]`}, "or records something else as well"},
		{"an app's approval", []string{`APPROVALS=[{"state":"approved","user":{"type":"Bot"},` +
			`"environments":[{"name":"release-withdrawal"}]}]`}, "GitHub records no person approving this run"},
		{"an approval by nobody named", []string{`APPROVALS=[{"state":"approved",` +
			`"environments":[{"name":"release-withdrawal"}]}]`}, "GitHub records no person approving this run"},
		{"a run started again", []string{"GITHUB_RUN_ATTEMPT=2"}, "this run was started again"},
		{"a manifest that is not signed", []string{"REFUSE_MANIFEST=yes"}, "is not signed as this repository signs a release's now"},
		{"a manifest of another release", []string{"MANIFEST=" + strings.ReplaceAll(string(publishedManifest(t)),
			"v9.9.9", oldestRelease)}, "published under v0.91.0 says it is v0.90.0"},
		{"a manifest that names its release alone", []string{`MANIFEST={"version":"v0.91.0"}`},
			"no deployment would take the manifest of v0.91.0"},
		{"a manifest that is not JSON", []string{"MANIFEST=oops"}, "no deployment would take the manifest of v0.91.0"},
		{"a manifest GitHub did not give", []string{"REFUSE_DOWNLOAD=yes"}, "could not read the manifest"},
		{"approvals that are not JSON", []string{"APPROVALS=oops"}, "could not read who approved this run"},
		{"approvals GitHub did not answer", []string{"APPROVALS_ERROR=HTTP 502"}, "could not read who approved this run"},
		{"a reviewer taken away since", []string{`ENVIRONMENT={"protection_rules":[]}`}, "has no required reviewer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			before := f.tip(t)

			out, err := f.withdraw(t, append([]string{"CONFIRM=" + f.token(t), "WITHDRAW=yes"}, tc.env...)...)
			if err == nil || !strings.Contains(out, tc.want) {
				t.Errorf("err = %v, want a refusal saying %q:\n%s", err, tc.want, out)
			}

			if f.tip(t) != before {
				t.Error("the channel moved")
			}

			// REFUSED BY THE SIGNATURE'S OWN CHECK, which says nothing of its own here.
			if strings.HasPrefix(tc.name, "a signature") {
				calls, err := os.ReadFile(f.calls)
				if err != nil {
					t.Fatalf("read the calls: %v", err)
				}

				lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
				if last := lines[len(lines)-1]; !strings.HasPrefix(last, "cosign verify-blob ") {
					t.Errorf("the last thing asked was %q, want the signature", last)
				}
			}
		})
	}
}

// AN ORDINARY RELEASE STILL TAKES THE CHANNEL: the first one ever, the next, and the fix
// after a withdrawal, which keeps the record of what was withdrawn.
func TestAReleaseAdvancesTheChannel(t *testing.T) {
	t.Parallel()

	const next = "v0.92.1"

	for _, tc := range []struct {
		name string
		put  func(t *testing.T, f withdrawal)
		keep bool
	}{
		{name: "the first ever", put: func(t *testing.T, f withdrawal) {
			t.Helper()
			fixtureGit(t, f.remote, "update-ref", "-d", "refs/heads/release-channel")
		}},
		{name: "the next", put: func(*testing.T, withdrawal) {}},
		{name: "the fix after a withdrawal", keep: true, put: func(t *testing.T, f withdrawal) {
			t.Helper()

			if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
				t.Fatalf("withdraw: %v\n%s", err, out)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			tc.put(t, f)
			fixtureGit(t, f.repo, "tag", "-a", next, "-m", next)

			parent := ""
			if tc.name != "the first ever" {
				parent = f.tip(t)
			}

			create := "BILLET_CHANNEL_CREATE="
			if parent == "" {
				// NOTHING IS MADE UNLESS SOMEBODY SAYS THERE NEVER WAS ONE: what is gone had the
				// record of withdrawals.
				if out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG="+next); err == nil ||
					!strings.Contains(out, "there is no release-channel branch") ||
					gitOutput(t, f.remote, "for-each-ref", "refs/heads/release-channel") != "" {
					t.Fatalf("a channel that is gone was made again (err = %v):\n%s", err, out)
				}

				create += "yes"
			}

			out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG="+next, create)
			if err != nil {
				t.Fatalf("advance: %v\n%s", err, out)
			}

			var named struct{ Tag string }
			if err := json.Unmarshal([]byte(gitOutput(t, f.remote, "show", "release-channel:stable.json")),
				&named); err != nil || named.Tag != next {
				t.Errorf("the channel names %q (err %v), want %s", named.Tag, err, next)
			}

			if got := strings.TrimSpace(gitOutput(t, f.remote, "log", "-1", "--format=%P", "release-channel")); got != parent {
				t.Errorf("its commit follows %q, want %q", got, parent)
			}

			if files := gitOutput(t, f.remote, "ls-tree", "--name-only", "release-channel"); strings.Contains(files,
				"withdrawn.tsv") != tc.keep || !strings.Contains(files, "stable.sigstore.json") {
				t.Errorf("the channel's branch holds %q, want the record of withdrawals = %v", files, tc.keep)
			}
		})
	}
}

// A RELEASE CUT BETWEEN THE TWO SINCE THE PREVIEW would be withdrawn unread.
func TestAWithdrawalRefusesAReleaseThePreviewDidNotName(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	before := f.tip(t)
	fixtureGit(t, f.repo, "tag", "-a", "v0.91.2", "-m", "v0.91.2")

	out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes")
	if err == nil || !strings.Contains(out, "preview it again") || f.tip(t) != before {
		t.Errorf("err = %v, want the confirmation refused:\n%s", err, out)
	}
}

// A FIX THAT TOOK THE CHANNEL WHILE THE WITHDRAWAL RAN is GitHub's latest release, not the
// older one this run had just marked.
func TestAWithdrawalLeavesAFixThatOvertookItAsTheLatest(t *testing.T) {
	t.Parallel()

	const fix = "v0.92.1"

	f, other := newWithdrawal(t), newWithdrawal(t)
	other.publish(t, fix, "")

	out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes",
		"ON_LATEST=git -C '"+f.remote+"' fetch --quiet '"+other.remote+"' +release-channel:release-channel")
	if err != nil || !strings.Contains(out, "has moved on to "+fix) {
		t.Fatalf("err = %v, want it to say the channel moved on:\n%s", err, out)
	}

	calls, err := os.ReadFile(f.calls)
	if err != nil {
		t.Fatalf("read the calls: %v", err)
	}

	if first, last := bytes.Index(calls, []byte("gh release edit "+earlierRelease+" ")),
		bytes.LastIndex(calls, []byte("gh release edit "+fix+" --repo acme/billet --latest")); first < 0 || last < first {
		t.Errorf("GitHub's latest release is not the fix:\n%s", calls)
	}
}

// A PRERELEASE'S TAG HOLDS NO RELEASE BACK.
func TestAPrereleaseHoldsNoReleaseBack(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")
	fixtureGit(t, f.repo, "tag", "-a", "v0.93.0-rc.1", "-m", "v0.93.0-rc.1")

	if out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.92.1"); err != nil ||
		!strings.Contains(gitOutput(t, f.remote, "show", "release-channel:stable.json"), `"v0.92.1"`) {
		t.Errorf("err = %v, want it on the channel:\n%s", err, out)
	}
}

// A CHANNEL THAT MOVED WHILE THE STATEMENT WAS SIGNED IS JUDGED AGAIN, never pushed over and
// never left to a rerun, which cannot get past the build: a fix takes it after a withdrawal's
// renewal, after a channel another run made, and after nothing it was itself withdrawn by.
func TestAReleaseJudgesAChannelThatMovedAgain(t *testing.T) {
	t.Parallel()

	const next = "v0.92.1"

	record := "stable\t" + withdrawnRelease + "\t" + earlierRelease + "\t2026-12-24\twhy\n"

	for _, tc := range []struct {
		name, names, withdrawn string
		first                  bool
		takes                  bool
		says                   string
	}{
		{name: "a renewal", names: earlierRelease, withdrawn: record, takes: true, says: "attempt 1 of 5"},
		{name: "another run made it", names: withdrawnRelease, first: true, takes: true, says: "attempt 1 of 5"},
		{name: "a newer release", names: "v0.93.0", says: "already names v0.93.0"},
		{name: "its own withdrawal", names: earlierRelease,
			withdrawn: record + "stable\t" + next + "\t" + earlierRelease + "\t2026-12-24\twhy\n", says: "never names it again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, other := newWithdrawal(t), newWithdrawal(t)
			moved := other.publish(t, tc.names, tc.withdrawn)
			fixtureGit(t, f.repo, "tag", "-a", next, "-m", next)

			if tc.first {
				fixtureGit(t, f.remote, "update-ref", "-d", "refs/heads/release-channel")
			}

			out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG="+next, "BILLET_CHANNEL_CREATE=yes",
				"ON_SIGN=[ -e '"+f.tools+"/moved' ] || { touch '"+f.tools+"/moved'; git -C '"+f.remote+
					"' fetch --quiet '"+other.remote+"' +release-channel:release-channel; }")
			if (err != nil) != (tc.name == "its own withdrawal") || !strings.Contains(out, tc.says) {
				t.Errorf("err = %v, want it to say %q:\n%s", err, tc.says, out)
			}

			if !tc.takes {
				if f.tip(t) != moved {
					t.Error("the channel was written over")
				}

				return
			}

			if parent := strings.TrimSpace(gitOutput(t, f.remote, "rev-parse", "release-channel^")); parent != moved ||
				!strings.Contains(gitOutput(t, f.remote, "show", "release-channel:stable.json"), `"`+next+`"`) {
				t.Errorf("the channel follows %s, want %s naming %s:\n%s", parent, moved, next, out)
			}

			if got := strings.Contains(gitOutput(t, f.remote, "ls-tree", "--name-only", "release-channel"),
				"withdrawn.tsv"); got != (tc.withdrawn != "") {
				t.Errorf("the record of withdrawals is there = %v", got)
			}
		})
	}
}

// A CHANNEL DELETED WHILE THE STATEMENT WAS SIGNED took the record of withdrawals with it,
// so a release does not make it again, and one that never stops moving is said.
func TestAReleaseThatCannotMoveTheChannelSaysWhat(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ on, says string }{
		"deleted": {"update-ref -d refs/heads/release-channel", "there is no release-channel branch, and with it went the record of what was withdrawn; restore it at"},
		"refused": {"", "cut the next release"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			before := f.tip(t)
			fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")

			on := "git -C '" + f.remote + "' " + tc.on
			if tc.on == "" {
				on = ":"

				if err := os.MkdirAll(filepath.Join(f.remote, "hooks"), 0o700); err != nil {
					t.Fatalf("make the hooks' directory: %v", err)
				}

				writeExecutable(t, filepath.Join(f.remote, "hooks", "pre-receive"), "#!/bin/sh\nexit 1\n")
			}

			out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.92.1", "BILLET_CHANNEL_CREATE=yes", "ON_SIGN="+on)
			if err == nil || !strings.Contains(out, tc.says) {
				t.Errorf("err = %v, want it to say %q:\n%s", err, tc.says, out)
			}

			heads := gitOutput(t, f.remote, "for-each-ref", "--format=%(objectname)", "refs/heads/release-channel")
			if want := map[string]string{"deleted": "", "refused": before + "\n"}[name]; heads != want {
				t.Errorf("the channel is at %q, want %q", heads, want)
			}
		})
	}
}

// A SLOW RELEASE JOB NEVER MOVES THE CHANNEL BACK, though the newer release's tag is gone
// from origin too: a later statement naming the older one reads as a withdrawal.
func TestAReleaseThatFinishesLateLeavesTheNewerOneOnTheChannel(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	before := f.tip(t)
	fixtureGit(t, f.repo, "tag", "-d", withdrawnRelease)
	fixtureGit(t, f.remote, "tag", "-d", withdrawnRelease)

	out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.91.1")
	if err != nil || !strings.Contains(out, "already names "+withdrawnRelease) {
		t.Errorf("err = %v, want it to leave the channel alone:\n%s", err, out)
	}

	if f.tip(t) != before {
		t.Error("the channel moved")
	}
}

// WITH NOBODY TO APPROVE IT, the preview says so and its confirmation is refused, so
// the signing job, which GitHub would run unasked, never starts.
func TestAWithdrawalNobodyWouldApproveIsRefused(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)

	for _, tc := range []struct{ name, env, want string }{
		{"no environment", "ENVIRONMENT_ERROR=Not Found (HTTP 404)", "there is no release-withdrawal environment"},
		{"no rule", `ENVIRONMENT={"protection_rules":[]}`, "has no required reviewer"},
		{"another rule", `ENVIRONMENT={"protection_rules":[{"type":"wait_timer"}]}`, "has no required reviewer"},
		{"no reviewer left", `ENVIRONMENT={"protection_rules":[{"type":"required_reviewers","reviewers":[]}]}`,
			"has no required reviewer"},
		{"not JSON", "ENVIRONMENT=oops", "reviewers could not be read"},
		{"no answer", "ENVIRONMENT_ERROR=Server Error (HTTP 502)", "could not be read: gh: Server Error"},
	} {
		output := filepath.Join(t.TempDir(), "output")

		preview, err := f.withdraw(t, tc.env)
		if err != nil || !strings.Contains(preview, tc.want) {
			t.Errorf("%s: the preview does not say %q (err %v):\n%s", tc.name, tc.want, err, preview)
		}

		out, err := f.withdraw(t, tc.env, "CONFIRM="+f.token(t), "GITHUB_OUTPUT="+output)
		if err == nil || !strings.Contains(out, tc.want) {
			t.Errorf("%s: err = %v, want a refusal saying %q:\n%s", tc.name, err, tc.want, out)
		}

		if answer, err := os.ReadFile(output); err == nil {
			t.Errorf("%s: the refused confirmation answered %q", tc.name, answer)
		}
	}
}

// A CHANNEL THAT MOVED AFTER THE PREVIEW is not the one that was read, and a release
// withdrawn before is not one to go back to.
func TestAWithdrawalIsOfTheChannelThatWasRead(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	token := f.token(t)

	moved := f.publish(t, withdrawnRelease, "stable\t"+oldestRelease+"\tv0.89.0\t2026-12-01\tslow\n")

	out, err := f.withdraw(t, "CONFIRM="+token, "WITHDRAW=yes")
	if err == nil || !strings.Contains(out, "preview it again") {
		t.Errorf("err = %v, want the old confirmation refused:\n%s", err, out)
	}

	out, err = f.withdraw(t, "GOOD="+oldestRelease)
	if err == nil || !strings.Contains(out, oldestRelease+" was itself withdrawn") {
		t.Errorf("err = %v, want a withdrawn release refused:\n%s", err, out)
	}

	if f.tip(t) != moved {
		t.Error("the channel moved")
	}

	// THE EARLIER RECORD IS KEPT beside the new one.
	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
		t.Fatalf("the withdrawal failed: %v\n%s", err, out)
	}

	if record := gitOutput(t, f.remote, "show", "release-channel:withdrawn.tsv"); !strings.HasPrefix(record,
		"stable\t"+oldestRelease+"\t") || strings.Count(record, "\n") != 3 {
		t.Errorf("the record is\n%s", record)
	}
}

// THE WORKFLOWS: by hand only, the signing left to release.yml, and neither of its
// jobs running for the other's caller.
func TestAWithdrawalIsDispatchedByHandAndSignedByTheReleaseWorkflow(t *testing.T) {
	t.Parallel()

	type job struct {
		If          string            `yaml:"if"`
		Environment string            `yaml:"environment"`
		Uses        string            `yaml:"uses"`
		With        map[string]string `yaml:"with"`
		Permissions map[string]string `yaml:"permissions"`
		Concurrency struct {
			Group  string `yaml:"group"`
			Cancel bool   `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
		Steps []struct {
			If  string            `yaml:"if"`
			Run string            `yaml:"run"`
			Env map[string]string `yaml:"env"`
		} `yaml:"steps"`
	}

	type workflow struct {
		On          map[string]yaml.Node `yaml:"on"`
		Concurrency struct {
			Group string `yaml:"group"`
		} `yaml:"concurrency"`
		Jobs map[string]job `yaml:"jobs"`
	}

	read := func(name string) workflow {
		body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		var w workflow
		if err := yaml.Unmarshal(body, &w); err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		return w
	}

	caller, release, cut := read("withdraw-release.yml"), read("release.yml"), read("cut-release.yml")

	if _, ok := caller.On["workflow_dispatch"]; !ok || len(caller.On) != 1 {
		t.Errorf("a withdrawal starts on %d events, want workflow_dispatch alone", len(caller.On))
	}

	// ONLY A CONFIRMATION THE PREVIEW TOOK WAITS WHERE A CUT WAITS: anything else in that
	// group would cancel a release waiting there.
	if g := caller.Jobs["withdraw"].Concurrency; caller.Concurrency.Group != "" || caller.Jobs["preview"].Concurrency.Group != "" ||
		cut.Concurrency.Group == "" || g.Group != cut.Concurrency.Group || g.Cancel {
		t.Errorf("a withdrawal waits in %q and its signing in %+v, want only the signing beside a cut, in %q",
			caller.Concurrency.Group, g, cut.Concurrency.Group)
	}

	if p := caller.Jobs["preview"].Permissions; p["contents"] != "read" || p["id-token"] != "" {
		t.Errorf("the preview may write or sign: %v", p)
	}

	call := caller.Jobs["withdraw"]
	if call.If != "needs.preview.outputs.confirmed == 'true'" ||
		call.Uses != "./.github/workflows/release.yml" || call.With["withdraw"] != "${{ inputs.bad }}" {
		t.Errorf("the withdrawal is called as %+v", call)
	}

	if _, ok := cut.Jobs["release"].With["withdraw"]; ok {
		t.Error("Cut Release asks for a withdrawal")
	}

	// THE CHANNEL'S RULES ARE THIS WORKFLOW'S, whatever tree the release was built from.
	build := release.Jobs["release"].Steps
	if got := build[len(build)-1].Run; got != ".billet-release-tools/scripts/advance-release-channel.sh" {
		t.Errorf("a release moves the channel with %q", got)
	}

	act := release.Jobs["withdraw"]

	if act.Environment != "release-withdrawal" {
		t.Errorf("the signing job runs in environment %q, so nobody approves it", act.Environment)
	}

	for scope, level := range act.Permissions {
		if call.Permissions[scope] != level || cut.Jobs["release"].Permissions[scope] != level {
			t.Errorf("a caller does not grant %s: %s, so GitHub refuses its whole run", scope, level)
		}
	}

	// ANOTHER BRANCH'S WORKFLOW CAN CALL THIS ONE, with its own copy of the checks.
	if !strings.Contains(act.If, "github.ref == 'refs/heads/main' && ") {
		t.Errorf("the signing job runs for a caller on any branch: %q", act.If)
	}

	// NOR IS A RELEASE BUILT FOR ONE: only for main, or for the run this file's own tag starts.
	if !strings.Contains(release.Jobs["release"].If, "&& (github.ref == 'refs/heads/main' || "+
		"startsWith(github.workflow_ref, 'billet-dev/billet/.github/workflows/release.yml@refs/tags/v')) &&") {
		t.Errorf("the build runs for a caller on any branch: %q", release.Jobs["release"].If)
	}

	// AND A TAG'S COPY OF IT, WHICH THE CONDITION LETS THROUGH, is held to its own signature
	// before anything of the tag's is checked out.
	if first := build[0]; first.If != "" || !strings.Contains(first.Run, "job_workflow_ref") {
		t.Errorf("a release asks who it would sign as in %+v, want its first step", first)
	}

	if !strings.HasSuffix(act.If, "&& inputs.withdraw") ||
		!strings.HasSuffix(release.Jobs["release"].If, "&& !inputs.withdraw") {
		t.Errorf("the two jobs do not exclude each other: %q and %q", act.If, release.Jobs["release"].If)
	}

	if first := act.Steps[0]; first.If != "" || !strings.Contains(first.Run, "$GITHUB_REF == refs/heads/main") {
		t.Errorf("the signing job begins with %+v, before it knows it is on main", first)
	}

	step := act.Steps[len(act.Steps)-1]
	if !strings.Contains(step.Run, "scripts/withdraw-release.sh") || step.Env["WITHDRAW"] != "yes" ||
		step.Env["CONFIRM"] != "${{ inputs.confirm }}" {
		t.Errorf("the withdrawal's last step is %+v", step)
	}
}

// A CHANNEL DELETED WHILE THE STATEMENT WAS SIGNED is not made again by the withdrawal.
func TestAWithdrawalDoesNotMakeADeletedChannelAgain(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)

	out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes",
		"ON_SIGN=git -C '"+f.remote+"' update-ref -d refs/heads/release-channel")
	if err == nil || !strings.Contains(out, "stale info") {
		t.Errorf("err = %v, want the push refused:\n%s", err, out)
	}

	if heads := gitOutput(t, f.remote, "for-each-ref", "refs/heads/release-channel"); heads != "" {
		t.Errorf("the channel was made again: %s", heads)
	}
}

// ONLY THE RELEASE THAT WAS WITHDRAWN IS RENEWED, not one recorded with it because it was
// between the two.
func TestARenewalNamesTheReleaseThatWasWithdrawn(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
		t.Fatalf("the withdrawal failed: %v\n%s", err, out)
	}

	if out, err := f.withdraw(t, "BAD=v0.91.1"); err == nil || !strings.Contains(out, "nothing to withdraw") {
		t.Errorf("err = %v, want the release between them refused:\n%s", err, out)
	}
}

// GITHUB'S LATEST RELEASE FOLLOWS THE CHANNEL, whatever a withdrawal that ran beside the
// release marked, and one that could not be marked is said.
func TestAReleaseThatTookTheChannelIsTheLatest(t *testing.T) {
	t.Parallel()

	for _, refused := range []bool{false, true} {
		f := newWithdrawal(t)
		fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")

		env := []string{"RELEASE_TAG=v0.92.1"}
		if refused {
			env = append(env, "REFUSE_LATEST=yes")
		}

		if out, err := f.run(t, "advance-release-channel.sh", env...); err != nil {
			t.Fatalf("advance: %v\n%s", err, out)
		}

		out, err := f.run(t, "mark-latest-release.sh", env...)
		if (err != nil) != refused || strings.Contains(out, "mark v0.92.1 as the latest") != refused {
			t.Errorf("with GitHub refusing = %v: %v\n%s", refused, err, out)
		}

		calls, err := os.ReadFile(f.calls)
		if err != nil || !strings.Contains(string(calls), "gh release edit v0.92.1 --repo acme/billet --latest\n") {
			t.Errorf("the release was not marked: %v\n%s", err, calls)
		}
	}
}

// AN OLD RELEASE'S RUN, STARTED AGAIN, HAS AN OLD COPY OF THE CHANNEL SCRIPT, which knows of
// no withdrawal. What stops it is the build before it, in the same job: its assets are
// already on the release, and GitHub refuses a second one of the same name.
func TestARerunOfAReleaseStopsBeforeTheChannel(t *testing.T) {
	t.Parallel()

	read := func(into any, path ...string) {
		t.Helper()

		body, err := os.ReadFile(filepath.Join(append([]string{".."}, path...)...))
		if err != nil {
			t.Fatalf("read %v: %v", path, err)
		}

		if err := yaml.Unmarshal(body, into); err != nil {
			t.Fatalf("parse %v: %v", path, err)
		}
	}

	var workflow struct {
		Jobs map[string]struct {
			Continue yaml.Node `yaml:"continue-on-error"`
			Steps    []struct {
				If   string `yaml:"if"`
				Uses string `yaml:"uses"`
				With struct {
					Args string `yaml:"args"`
				} `yaml:"with"`
				Run      string    `yaml:"run"`
				Continue yaml.Node `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}

	read(&workflow, ".github", "workflows", "release.yml")

	moved := 0

	for name, job := range workflow.Jobs {
		built := -1

		for i, step := range job.Steps {
			if built < 0 && strings.HasPrefix(step.Uses, "goreleaser/goreleaser-action@") &&
				step.With.Args == "release --clean" {
				built = i
			}

			if !strings.Contains(step.Run, "advance-release-channel.sh") {
				continue
			}

			moved++

			if built < 0 {
				t.Errorf("job %s moves the channel without building first, so its rerun moves it again", name)
			}
		}

		for i, step := range job.Steps {
			if built >= 0 && i >= built && (step.If != "" || !step.Continue.IsZero()) {
				t.Errorf("job %s has a step that runs, or lets the next one run, after a failure: %+v", name, step)
			}
		}

		if !job.Continue.IsZero() {
			t.Errorf("job %s may fail and be called a success", name)
		}
	}

	if moved != 1 {
		t.Errorf("the channel is moved by %d steps, want one", moved)
	}

	var config struct {
		Release map[string]yaml.Node `yaml:"release"`
	}

	read(&config, ".goreleaser.yaml")

	if len(config.Release) == 0 {
		t.Fatal(".goreleaser.yaml has no release block")
	}

	for _, key := range []string{"replace_existing_artifacts", "skip_upload", "disable"} {
		if _, ok := config.Release[key]; ok {
			t.Errorf("release.%s lets a build of a published release succeed", key)
		}
	}
}

// A RELEASE SLOW TO MARK ITSELF THE LATEST reads the channel after it did, so a withdrawal
// that finished meanwhile is not undone where install.sh falls back.
func TestAReleaseSlowToMarkItselfLeavesAWithdrawalStanding(t *testing.T) {
	t.Parallel()

	const next = "v0.92.1"

	f, other := newWithdrawal(t), newWithdrawal(t)
	other.publish(t, earlierRelease, "stable\t"+next+"\t"+earlierRelease+"\t2026-12-24\twhy\n")
	fixtureGit(t, f.repo, "tag", "-a", next, "-m", next)

	if out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG="+next); err != nil {
		t.Fatalf("advance: %v\n%s", err, out)
	}

	if out, err := f.run(t, "mark-latest-release.sh", "LATEST_OF="+next,
		"ON_LATEST=git -C '"+f.remote+"' fetch --quiet '"+other.remote+"' +release-channel:release-channel"); err != nil {
		t.Fatalf("mark: %v\n%s", err, out)
	}

	calls, err := os.ReadFile(f.calls)
	if err != nil {
		t.Fatalf("read the calls: %v", err)
	}

	if first, last := bytes.Index(calls, []byte("gh release edit "+next+" ")),
		bytes.LastIndex(calls, []byte("gh release edit "+earlierRelease+" ")); first < 0 || last < first {
		t.Errorf("GitHub's latest release is not the one the channel went back to:\n%s", calls)
	}
}

// WHO A TAG'S RUN WOULD SIGN AS is read from the token cosign would sign with: its own file at
// its own ref, or nothing is built.
func TestATagsRunNeverSignsAsMain(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				If  string `yaml:"if"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	const file = "acme/billet/.github/workflows/release.yml@refs/"

	// NO CONDITION OF GITHUB'S DECIDES IT: they ignore case, and Main is another branch.
	for _, job := range []string{"release", "withdraw"} {
		if step := workflow.Jobs[job].Steps[0]; step.If != "" || !strings.Contains(step.Run, "$GITHUB_REF == refs/heads/main") {
			t.Errorf("%s begins with %q under %q", job, step.Run, step.If)
		}
	}

	for ref, ok := range map[string]bool{"refs/heads/main": true, "refs/heads/Main": false} {
		cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", workflow.Jobs["withdraw"].Steps[0].Run)
		cmd.Env = append(os.Environ(), "GITHUB_REF="+ref)

		if out, err := cmd.CombinedOutput(); (err == nil) != ok {
			t.Errorf("a withdrawal from %s: err = %v, want it to go on = %v:\n%s", ref, err, ok, out)
		}
	}

	for name, tc := range map[string]struct {
		claims string
		ref    string
		ok     bool
	}{
		"main itself":   {ref: "refs/heads/main", ok: true},
		"Main":          {claims: `{"job_workflow_ref":"` + file + `heads/Main"}`, ref: "refs/heads/Main"},
		"Main as main":  {claims: `{"job_workflow_ref":"` + file + `heads/main"}`, ref: "refs/heads/Main"},
		"its own":       {claims: `{"job_workflow_ref":"` + file + `tags/v0.92.1","note":"~~~???"}`, ok: true},
		"main's":        {claims: `{"job_workflow_ref":"` + file + `heads/main"}`},
		"another tag's": {claims: `{"job_workflow_ref":"` + file + `tags/v0.92.10"}`},
		"nobody's":      {claims: `{}`},
		"no answer":     {},
	} {
		tools := t.TempDir()
		token := `{"value":"head.` + base64.RawURLEncoding.EncodeToString([]byte(tc.claims)) + `.sign"}`
		status := "0"

		if tc.claims == "" {
			token, status = "", "22"
		}

		writeExecutable(t, filepath.Join(tools, "curl"), "#!/bin/sh\nprintf '%s' '"+token+"'\nexit "+status+"\n")

		cmd := exec.CommandContext(t.Context(), "bash", "-c", workflow.Jobs["release"].Steps[0].Run)
		cmd.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GITHUB_REPOSITORY=acme/billet", "GITHUB_REF="+cmp.Or(tc.ref, "refs/tags/v0.92.1"),
			"ACTIONS_ID_TOKEN_REQUEST_TOKEN=t", "ACTIONS_ID_TOKEN_REQUEST_URL=https://token.example/?a=b")

		if out, err := cmd.CombinedOutput(); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want it to go on = %v:\n%s", name, err, tc.ok, out)
		}
	}
}

// A RELEASE'S STATEMENT FOLLOWS THE ONE IT REPLACES IN TIME, whatever the clock that made
// that one said, in both scripts: a deployment orders the two by nothing else.
func TestAChannelsStatementsAreDatedInOrder(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	ahead := time.Now().Add(3 * time.Minute)
	f.publishAt(t, withdrawnRelease, "", ahead)

	published := func() time.Time {
		var said struct {
			At time.Time `json:"published_at"`
		}

		if err := json.Unmarshal([]byte(gitOutput(t, f.remote, "show", "release-channel:stable.json")), &said); err != nil {
			t.Fatalf("read the statement: %v", err)
		}

		return said.At
	}

	if out, err := f.withdraw(t, "CONFIRM="+f.token(t), "WITHDRAW=yes"); err != nil {
		t.Fatalf("withdraw: %v\n%s", err, out)
	}

	withdrawn := published()
	if !withdrawn.After(ahead) {
		t.Errorf("the withdrawal is dated %s, not after the release's %s", withdrawn, ahead)
	}

	fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")

	if out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.92.1"); err != nil {
		t.Fatalf("advance: %v\n%s", err, out)
	}

	if fix := published(); !fix.After(withdrawn) {
		t.Errorf("the fix is dated %s, not after the withdrawal's %s", fix, withdrawn)
	}
}

// A HOTFIX ON AN OLDER SERIES leaves GitHub's latest release the one the channel names.
func TestAHotfixIsNotLeftAsTheLatest(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	before := f.tip(t)

	out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.91.1")
	if err != nil || f.tip(t) != before {
		t.Fatalf("err = %v, want the channel left alone:\n%s", err, out)
	}

	if out, err := f.run(t, "mark-latest-release.sh"); err != nil {
		t.Fatalf("mark: %v\n%s", err, out)
	}

	if calls, err := os.ReadFile(f.calls); err != nil ||
		!strings.Contains(string(calls), "gh release edit "+withdrawnRelease+" --repo acme/billet --latest") {
		t.Errorf("GitHub's latest release was not put back (err %v):\n%s", err, calls)
	}
}

// A RELEASE THAT FINISHED AFTER A NEWER ONE WAS CUT leaves the channel alone, though its
// checkout has no tag of the newer one and the channel was put back from before it: whether
// the tag was there all along or came while the statement was signed.
func TestALateReleaseGivesWayToATagOnlyOriginHas(t *testing.T) {
	t.Parallel()

	for _, during := range []bool{false, true} {
		f := newWithdrawal(t)
		before := f.publish(t, earlierRelease, "")
		fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")
		fixtureGit(t, f.repo, "tag", "-a", "v0.93.0", "-m", "v0.93.0")
		fixtureGit(t, f.repo, "push", "--quiet", "origin", "v0.93.0^{commit}:refs/heads/kept")

		env := []string{"RELEASE_TAG=v0.92.1"}
		if during {
			// The channel moves as well, so the push is refused and everything is judged again.
			env = append(env, "ON_SIGN=git -C '"+f.remote+"' tag v0.93.0 kept && git -C '"+f.remote+
				"' update-ref refs/heads/release-channel \"$(git -C '"+f.remote+
				"' -c user.name=t -c user.email=t@t commit-tree release-channel^{tree} -p release-channel -m moved)\"")
		} else {
			fixtureGit(t, f.remote, "tag", "v0.93.0", "kept")
		}

		fixtureGit(t, f.repo, "tag", "-d", "v0.93.0")

		out, err := f.run(t, "advance-release-channel.sh", env...)
		if err != nil || !strings.Contains(out, "v0.93.0 is newer than v0.92.1") {
			t.Errorf("during = %v: err = %v, want it to give way:\n%s", during, err, out)
		}

		if !strings.Contains(gitOutput(t, f.remote, "show", "release-channel:stable.json"), `"`+earlierRelease+`"`) ||
			(!during && f.tip(t) != before) {
			t.Errorf("during = %v: the channel moved", during)
		}
	}
}

// A BRANCH PUT BACK WITHOUT ITS STATEMENT is not written over unless a person says so.
func TestAReleaseRefusesABranchWithNoStatement(t *testing.T) {
	t.Parallel()

	f := newWithdrawal(t)
	fixtureGit(t, f.repo, "tag", "-a", "v0.92.1", "-m", "v0.92.1")
	fixtureGit(t, f.repo, "push", "--quiet", "--force", "origin", "HEAD:refs/heads/release-channel")
	before := f.tip(t)

	out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.92.1")
	if err == nil || !strings.Contains(out, "branch has no stable.json") || f.tip(t) != before {
		t.Errorf("err = %v, want it refused and the branch left alone:\n%s", err, out)
	}

	if out, err := f.run(t, "advance-release-channel.sh", "RELEASE_TAG=v0.92.1", "BILLET_CHANNEL_CREATE=yes"); err != nil {
		t.Errorf("a person who said so was refused: %v\n%s", err, out)
	}
}

// GITHUB'S LATEST IS MARKED ONLY FROM A STATEMENT A DEPLOYMENT WOULD TAKE, since install.sh
// falls back to it.
func TestTheLatestIsMarkedOnlyFromAChannelThatIsProved(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, withdrawn, env, was, is, says string }{
		{name: "proved"},
		{name: "another statement's bundle", was: `"v0.92.0"`, is: `"v0.92.9"`, says: "could not be read and proved"},
		{name: "another channel's", was: `"stable"`, is: `"candidate"`, says: "could not be read and proved"},
		{name: "another release was withdrawn", withdrawn: "stable\tv0.93.0\t" + withdrawnRelease + "\t2026-12-24\twhy\n"},
		{name: "not signed", env: "REFUSE_MANIFEST=yes", says: "could not be read and proved"},
		{name: "withdrawn", withdrawn: "stable\t" + withdrawnRelease + "\t" + earlierRelease + "\t2026-12-24\twhy\n",
			says: "its own record says was withdrawn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			f.publish(t, withdrawnRelease, tc.withdrawn)

			if tc.was != "" {
				body := gitOutput(t, f.remote, "show", "release-channel:stable.json")
				bundle := gitOutput(t, f.remote, "show", "release-channel:stable.sigstore.json")
				changed := strings.Replace(body, tc.was, tc.is, 1)

				if changed == body {
					t.Fatalf("the statement does not hold %s:\n%s", tc.was, body)
				}

				if tc.is == `"candidate"` {
					bundle = signs(changed)
				}

				f.put(t, map[string]string{"stable.json": changed, "stable.sigstore.json": bundle})
			}

			out, err := f.run(t, "mark-latest-release.sh", tc.env)
			if (err != nil) != (tc.says != "") || !strings.Contains(out, tc.says) {
				t.Errorf("err = %v, want it to say %q:\n%s", err, tc.says, out)
			}

			calls, err := os.ReadFile(f.calls)
			if err != nil {
				t.Fatalf("read the calls: %v", err)
			}

			if got := strings.Contains(string(calls), "gh release edit"); got != (tc.says == "") {
				t.Errorf("a release was marked = %v:\n%s", got, calls)
			}
		})
	}
}

// A RELEASE IS NEVER THE LATEST BY BEING PUBLISHED: only mark-latest-release.sh says which is.
func TestPublishingMarksNoReleaseAsTheLatest(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(filepath.Join("..", ".goreleaser.yaml"))
	if err != nil {
		t.Fatalf("read the configuration: %v", err)
	}

	var config struct {
		Release struct {
			MakeLatest *bool `yaml:"make_latest"`
		} `yaml:"release"`
	}
	if err := yaml.Unmarshal(body, &config); err != nil {
		t.Fatalf("parse the configuration: %v", err)
	}

	if m := config.Release.MakeLatest; m == nil || *m {
		t.Error("publishing a release makes it GitHub's latest")
	}
}

// WHAT A FAILED UPDATE GOES BACK TO is the newest other release: never a prerelease, which a
// manifest may not name, nothing where there is none, and no answer where git gave none.
func TestARollbackTargetIsAnotherRelease(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	script := ""

	for _, step := range workflow.Jobs["release"].Steps {
		if step.Name == "Work out the rollback target" {
			script = step.Run
		}
	}

	if script == "" {
		t.Fatal("no step works out the rollback target")
	}

	for _, tc := range []struct {
		name, want string
		tags       []string
		broken     bool
	}{
		{name: "a prerelease is newer", tags: []string{"v0", "v0.9.0", "v0.10.0", "v0.92.1", "v0.93.0-rc.1", "v9.01.0"}, want: "v0.10.0"},
		{name: "the first release", tags: []string{"v0.92.1"}},
		{name: "no repository", broken: true},
	} {
		dir := t.TempDir()
		if !tc.broken {
			dir = newRepo(t)
			commit(t, dir, "a release")
		}

		for _, tag := range tc.tags {
			fixtureGit(t, dir, "tag", tag)
		}

		said := filepath.Join(t.TempDir(), "env")
		cmd := exec.CommandContext(t.Context(), "bash", "-e", "-c", script)
		cmd.Dir = dir
		cmd.Env = append(fixtureGitEnv(), "RELEASE_TAG=v0.92.1", "GITHUB_ENV="+said)

		out, err := cmd.CombinedOutput()
		if (err != nil) != tc.broken {
			t.Errorf("%s: err = %v:\n%s", tc.name, err, out)
		}

		if tc.broken {
			continue
		}

		if got, err := os.ReadFile(said); err != nil || string(got) != "BILLET_ROLLBACK_TO="+tc.want+"\n" {
			t.Errorf("%s: it said %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
}

// THE LATEST IS MARKED IN A JOB OF ITS OWN, by main's rules and with nothing to sign with, so
// one GitHub refused is run again without the build.
func TestTheLatestIsMarkedApartFromTheBuild(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Needs       string            `yaml:"needs"`
			If          string            `yaml:"if"`
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Run      string            `yaml:"run"`
				If       string            `yaml:"if"`
				Continue any               `yaml:"continue-on-error"`
				With     map[string]string `yaml:"with"`
			} `yaml:"steps"`
			Continue any `yaml:"continue-on-error"`
		} `yaml:"jobs"`
	}

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	mark := workflow.Jobs["latest"]
	if mark.Needs != "release" || mark.If != "" || len(mark.Permissions) != 1 || mark.Permissions["contents"] != "write" ||
		len(mark.Steps) == 0 || mark.Steps[0].With["ref"] != "${{ github.workflow_sha }}" ||
		mark.Steps[len(mark.Steps)-1].Run != "scripts/mark-latest-release.sh" {
		t.Errorf("the latest release is marked by %+v", mark)
	}

	// A MARK GITHUB REFUSED FAILS THE JOB, or v0 would move past it.
	if last := mark.Steps[len(mark.Steps)-1]; mark.Continue != nil || last.Continue != nil || last.If != "" {
		t.Errorf("a refused mark does not fail the job: %+v", mark)
	}
}

// v0 FOLLOWS THE CHANNEL: its job run again for a release that was withdrawn, or that a
// newer one replaced, moves nobody back.
func TestTheMajorMovesOnlyToTheReleaseTheChannelNames(t *testing.T) {
	t.Parallel()

	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}

	body, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "cut-release.yml"))
	if err != nil {
		t.Fatalf("read the workflow: %v", err)
	}

	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatalf("parse the workflow: %v", err)
	}

	script := ""

	for _, step := range workflow.Jobs["advance-major"].Steps {
		if step.Name == "Point the major tag at the accepted release" {
			script = step.Run
		}
	}

	if script == "" {
		t.Fatal("no step moves the major tag")
	}

	scripts, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("absolute scripts path: %v", err)
	}

	for _, tc := range []struct {
		name, names, env string
		moves, fails     bool
	}{
		{name: "the release it names", names: withdrawnRelease, moves: true},
		{name: "withdrawn since", names: earlierRelease},
		{name: "replaced since", names: "v0.93.0"},
		{name: "a channel not proved", names: withdrawnRelease, env: "REFUSE_MANIFEST=yes", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newWithdrawal(t)
			f.publish(t, tc.names, "")

			// THE TAG STARTS ON ANOTHER COMMIT than the release's, or a move shows nothing.
			released := gitOutput(t, f.remote, "rev-parse", withdrawnRelease+"^{commit}")
			commit(t, f.repo, "another release")
			fixtureGit(t, f.repo, "tag", "-f", "-a", "v0", "-m", "v0")
			fixtureGit(t, f.repo, "push", "--quiet", "--force", "origin", "refs/tags/v0")

			before := gitOutput(t, f.remote, "rev-parse", "v0^{commit}")
			if before == released {
				t.Fatal("v0 already names the release")
			}

			f.repo = checkedOut(t, f.repo, f.remote)

			if err := os.Symlink(scripts, filepath.Join(f.repo, "scripts")); err != nil {
				t.Fatalf("link the scripts: %v", err)
			}

			step := filepath.Join(t.TempDir(), "step")
			writeExecutable(t, step, "#!/usr/bin/env bash\n"+script)

			out, err := f.run(t, step, "TAG="+withdrawnRelease, tc.env,
				"GITHUB_STEP_SUMMARY="+filepath.Join(t.TempDir(), "summary"))
			if (err != nil) != tc.fails {
				t.Fatalf("err = %v:\n%s", err, out)
			}

			want := before
			if tc.moves {
				want = released
			}

			if got := gitOutput(t, f.remote, "rev-parse", "v0^{commit}"); got != want {
				t.Errorf("v0 names %s, want %s:\n%s", got, want, out)
			}

			if tc.moves {
				fetchedNoHistory(t, f.repo, withdrawnRelease)
			}
		})
	}
}
