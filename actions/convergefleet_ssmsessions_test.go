package actions_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// THE SESSIONS A RUN LEFT OPEN (#2417): ended where the role session name is this run's,
// counted and left where it is not, and never a reason to fail the job.

// fakeBoto3 answers from the document BILLET_FAKE_AWS holds and records every call. It
// judges nothing: what it is asked is what a test reads.
const fakeBoto3 = `
import json, os
import botocore.exceptions as e

doc = json.loads(os.environ["BILLET_FAKE_AWS"])

def call(service, region, op, **kw):
    with open(os.environ["BILLET_FAKE_CALLS"], "a") as f:
        f.write(json.dumps({"service": service, "region": region, "op": op, "args": kw}) + "\n")
    code = doc.get("refuse", {}).get(op)
    if code == "offline":
        raise e.EndpointConnectionError()
    if code == "bug":
        raise KeyError("arn:aws:sts::123456789012:assumed-role/x")
    if code:
        raise e.ClientError({"ResponseMetadata": {"HTTPStatusCode": 500 if code.startswith("Internal") else 400}, "Error": {"Code": code, "Message": "User: arn:aws:sts::123456789012:assumed-role/x is not authorized"}}, op)

class Client:
    def __init__(self, service, region_name=None, config=None):
        self.service, self.region = service, region_name
    def get_caller_identity(self):
        call(self.service, self.region, "whoami")
        return {"UserId": doc["user"]}
    def get_paginator(self, op):
        assert op == "describe_sessions"
        return self
    def paginate(self, **kw):
        call(self.service, self.region, "list", **kw)
        ids = doc.get("sessions", {}).get(kw["Filters"][0]["value"], [])
        for i in range(0, len(ids) or 1, 2):
            yield {"Sessions": [{"SessionId": s} for s in ids[i:i + 2]]}
            call(self.service, self.region, "page after " + str(i))
    def terminate_session(self, **kw):
        call(self.service, self.region, "end", **kw)

client = Client
`

type fakeAWS struct {
	User     string              `json:"user"`
	Sessions map[string][]string `json:"sessions,omitempty"`
	Refuse   map[string]string   `json:"refuse,omitempty"`
}

// endSessions runs end-ssm-sessions.sh over a file of targets and answers what it said
// and the sessions it asked to end, each as region and id.
func endSessions(t *testing.T, targets string, aws fakeAWS) (string, []string) {
	t.Helper()
	f := newConvergeFixture(t)
	mods := filepath.Join(f.dir, "modules")
	for name, body := range map[string]string{
		"boto3/__init__.py":      fakeBoto3,
		"botocore/__init__.py":   "",
		"botocore/config.py":     "class Config:\n    def __init__(self, **kw):\n        pass\n",
		"botocore/exceptions.py": "class BotoCoreError(Exception):\n    pass\nclass EndpointConnectionError(BotoCoreError):\n    pass\nclass ClientError(Exception):\n    def __init__(self, response, op):\n        super().__init__(response['Error']['Message'])\n        self.response = response\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(mods, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mods, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	python := filepath.Join(f.runnerTm, "billet-ansible", "bin", "python")
	if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := forkSafeWriteFile(python, []byte("#!/bin/sh\nexec '"+realPython3(t)+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if targets != "" {
		if err := os.WriteFile(filepath.Join(f.runnerTm, "billet-ssm-targets"), []byte(targets), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := json.Marshal(aws)
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(f.dir, "aws-calls")
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join("converge-fleet", "end-ssm-sessions.sh"))
	cmd.Env = []string{
		"PATH=" + f.bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + f.runnerTm, "PYTHONPATH=" + mods,
		"BILLET_FAKE_AWS=" + string(doc), "BILLET_FAKE_CALLS=" + calls,
		"GITHUB_RUN_ID=5096", "GITHUB_RUN_ATTEMPT=2",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("a session left open failed the job: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "123456789012") || strings.Contains(string(out), "Traceback") {
		t.Fatalf("the step quotes AWS's own message or a trace:\n%s", out)
	}
	raw, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var ended, listed []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var c struct {
			Service, Region, Op string
			Args                json.RawMessage
		}
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		switch c.Op {
		case "whoami":
			if c.Service != "sts" {
				t.Errorf("the caller is asked of %s, which cannot say", c.Service)
			}
		case "list":
			listed = append(listed, c.Service+" "+c.Region+" "+string(c.Args))
		case "end":
			var args struct{ SessionId string }
			if err := json.Unmarshal(c.Args, &args); err != nil {
				t.Fatal(err)
			}
			ended = append(ended, c.Region+" "+args.SessionId)
		}
	}
	// EVERY LISTING IS OF ONE OF THIS RUN'S HOSTS, in its region, its active sessions alone.
	for _, l := range listed {
		if !slices.Contains([]string{
			`ssm us-west-2 {"State": "Active", "Filters": [{"key": "Target", "value": "i-0aaaaaaaaaaaaaaa1"}]}`,
			`ssm eu-west-1 {"State": "Active", "Filters": [{"key": "Target", "value": "i-0bbbbbbbbbbbbbbb2"}]}`,
		}, l) {
			t.Errorf("a listing is not of a host's active sessions: %s", l)
		}
	}
	return string(out), ended
}

const twoTargets = "i-0aaaaaaaaaaaaaaa1 us-west-2\ni-0bbbbbbbbbbbbbbb2 eu-west-1\n"

func TestARunEndsTheSessionsItLeftOpenAndNobodyElses(t *testing.T) {
	t.Parallel()

	out, ended := endSessions(t, twoTargets, fakeAWS{
		User: "AROAEXAMPLE:billet-converge-5096-2",
		Sessions: map[string][]string{
			// Its own on two pages, among another run's, one whose name only begins as this
			// one does, and one of another name altogether.
			"i-0aaaaaaaaaaaaaaa1": {
				"billet-converge-5096-2-0a1b2c", "billet-converge-5096-1-0a1b2c",
				"billet-converge-5096-2-again-0a1b2c", "someone-0a1b2c", "billet-converge-5096-2-9Z8y7x",
			},
			"i-0bbbbbbbbbbbbbbb2": {"billet-converge-5096-2-3d4e5f"},
		},
	})
	want := []string{
		"eu-west-1 billet-converge-5096-2-3d4e5f",
		"us-west-2 billet-converge-5096-2-0a1b2c",
		"us-west-2 billet-converge-5096-2-9Z8y7x",
	}
	slices.Sort(ended)
	if !slices.Equal(ended, want) {
		t.Errorf("the run ended %q, want %q", ended, want)
	}
	if !strings.Contains(out, "ended 3 SSM sessions this run had left open") || strings.Contains(out, "::warning::") {
		t.Errorf("the run does not say plainly what it ended:\n%s", out)
	}
}

func TestANameAnotherJobMayShareEndsNoSession(t *testing.T) {
	t.Parallel()

	for name, user := range map[string]string{
		"the credentials action's default": "AROAEXAMPLE:GitHubActions",
		"another attempt":                  "AROAEXAMPLE:billet-converge-5096-1",
		"another run":                      "AROAEXAMPLE:billet-converge-15096-2",
		"a longer attempt":                 "AROAEXAMPLE:billet-converge-5096-21",
		"the run without its attempt":      "AROAEXAMPLE:billet-converge-5096",
		"another run's after this one's":   "AROAEXAMPLE:billet-5096-2-5097-1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, session, _ := strings.Cut(user, ":")
			out, ended := endSessions(t, twoTargets, fakeAWS{User: user, Sessions: map[string][]string{
				"i-0aaaaaaaaaaaaaaa1": {session + "-0a1b2c", "someone-0a1b2c"},
			}})
			if len(ended) != 0 {
				t.Errorf("sessions another job may hold were ended: %q", ended)
			}
			if !strings.Contains(out, "::warning::this action ends no SSM session") || !strings.Contains(out, "1 under it are active") ||
				!strings.Contains(out, "Give configure-aws-credentials a role-session-name ending in ${{ github.run_id }}-${{ github.run_attempt }}.") {
				t.Errorf("the run does not say that it ends none, why, and what to change:\n%s", out)
			}
		})
	}
}

func TestACallerWithNoSessionNameEndsNothing(t *testing.T) {
	t.Parallel()

	out, ended := endSessions(t, twoTargets, fakeAWS{User: "AIDAEXAMPLE", Sessions: map[string][]string{
		"i-0aaaaaaaaaaaaaaa1": {"-0a1b2c", "someone-0a1b2c"},
	}})
	if len(ended) != 0 || !strings.Contains(out, "::warning::this action ends no SSM session, and cannot tell") || strings.Contains(out, "are active") {
		t.Errorf("a caller with no session name ended %q and said:\n%s", ended, out)
	}
}

func TestWhatCouldNotBeEndedOrToldIsSaid(t *testing.T) {
	t.Parallel()

	mine := map[string][]string{"i-0aaaaaaaaaaaaaaa1": {"billet-converge-5096-2-0a1b2c", "billet-converge-5096-2-9z8y7x"}}
	for name, tc := range map[string]struct {
		refuse map[string]string
		want   string
	}{
		"a refused end": {map[string]string{"end": "AccessDeniedException"},
			"::warning::AWS refused to end 2 SSM sessions this run opened (AccessDeniedException)"},
		"an unread list": {map[string]string{"list": "ThrottlingException"},
			"::warning::whether this run left an SSM session open could not be told on i-0bbbbbbbbbbbbbbb2 (ThrottlingException), i-0aaaaaaaaaaaaaaa1 (ThrottlingException)"},
		"an unknown caller": {map[string]string{"whoami": "ExpiredToken"},
			"could not be told: AWS did not say who is asking (ExpiredToken)"},
		"an end AWS did not answer": {map[string]string{"end": "offline"},
			"::warning::whether 2 SSM sessions this run opened were ended could not be told: AWS gave no sure answer (EndpointConnectionError)"},
		"an end AWS failed over": {map[string]string{"end": "InternalServerError"},
			"::warning::whether 2 SSM sessions this run opened were ended could not be told: AWS gave no sure answer (InternalServerError)"},
		"a listing of another shape": {map[string]string{"list": "bug"},
			"::warning::whether this run left an SSM session open could not be told on i-0bbbbbbbbbbbbbbb2 (KeyError), i-0aaaaaaaaaaaaaaa1 (KeyError)"},
		"a caller of another shape": {map[string]string{"whoami": "bug"},
			"::warning::whether this run left an SSM session open could not be told: the check failed (KeyError)"},
		"no way to AWS": {map[string]string{"whoami": "offline"},
			"could not be told: AWS did not say who is asking (EndpointConnectionError)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, _ := endSessions(t, twoTargets, fakeAWS{User: "AROAEXAMPLE:billet-converge-5096-2", Sessions: mine, Refuse: tc.refuse})
			if !strings.Contains(out, tc.want) || strings.Contains(out, "this run had left open") {
				t.Errorf("the step does not say %q alone:\n%s", tc.want, out)
			}
		})
	}
}

// A LATER PAGE THAT FAILS takes back none of the sessions an earlier one named, and a
// count over a list that was not whole says so.
func TestAListCutShortKeepsWhatItSaid(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		user   string
		refuse string
		ended  int
		want   string
	}{
		"this run's name":       {"billet-converge-5096-2", "ThrottlingException", 2, "ended 2 SSM sessions this run had left open"},
		"a page of other shape": {"billet-converge-5096-2", "bug", 2, "ended 2 SSM sessions this run had left open"},
		"a shared name":         {"GitHubActions", "ThrottlingException", 0, "At least 2 under it are active on this run's hosts"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, ended := endSessions(t, "i-0aaaaaaaaaaaaaaa1 us-west-2\n", fakeAWS{
				User:     "AROAEXAMPLE:" + tc.user,
				Sessions: map[string][]string{"i-0aaaaaaaaaaaaaaa1": {tc.user + "-0a", tc.user + "-0b", tc.user + "-0c"}},
				Refuse:   map[string]string{"page after 0": tc.refuse},
			})
			if len(ended) != tc.ended || !strings.Contains(out, tc.want) ||
				!strings.Contains(out, "could not be told on i-0aaaaaaaaaaaaaaa1 (") {
				t.Errorf("a list cut short ended %q, want %d, and said:\n%s", ended, tc.ended, out)
			}
		})
	}
}

func TestARecordOfHostsThatDoesNotReadIsSaid(t *testing.T) {
	t.Parallel()

	out, ended := endSessions(t, "i-0aaaaaaaaaaaaaaa1\n", fakeAWS{User: "AROAEXAMPLE:billet-converge-5096-2"})
	if len(ended) != 0 || !strings.Contains(out, "::warning::whether this run left an SSM session open could not be told: the check failed (ValueError)") {
		t.Errorf("a record of hosts that does not read ended %q and said:\n%s", ended, out)
	}
}

func TestARunThatRenderedNoHostAsksAWSNothing(t *testing.T) {
	t.Parallel()

	out, ended := endSessions(t, "", fakeAWS{User: "AROAEXAMPLE:billet-converge-5096-2", Refuse: map[string]string{"whoami": "ExpiredToken"}})
	if out != "" || len(ended) != 0 {
		t.Errorf("a run that opened no session said %q and ended %q", out, ended)
	}
}

// THE HOSTS LOOKED AT ARE THE ONES THE RUN RENDERED, and the file goes with the run.
func TestTheRunRecordsWhereItsSessionsAre(t *testing.T) {
	t.Parallel()
	f := newConvergeFixture(t)

	if out, err := f.run(t, ssmRun(convergeRun{})); err != nil {
		t.Fatalf("a reachable SSM fleet was refused: %v\n%s", err, out)
	}
	path := filepath.Join(f.runnerTm, "billet-ssm-targets")
	if got, want := string(readRecorded(t, path)), "i-0aaaaaaaaaaaaaaa1 us-west-2\ni-0bbbbbbbbbbbbbbb2 us-west-2\n"; got != want {
		t.Errorf("the run's hosts are %q, want %q", got, want)
	}
	if out, err := runCleanup(t, f, "0"); err != nil {
		t.Fatalf("cleanup failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the run's hosts survived its cleanup: %v", err)
	}
}

// ON EVERY PATH, after the guard's release, which opens sessions of its own, and before
// the cleanup, which removes the hosts' file.
func TestTheActionEndsItsSessionsBetweenTheReleaseAndTheCleanup(t *testing.T) {
	t.Parallel()

	action := string(readRecorded(t, filepath.Join("converge-fleet", "action.yml")))
	release := strings.Index(action, "/release-guard.sh\"")
	end := strings.Index(action, "/end-ssm-sessions.sh\"")
	cleanup := strings.Index(action, "/cleanup.sh\"")
	if release < 0 || end < release || cleanup < end {
		t.Fatalf("the steps are at %d, %d and %d, want the release, the sessions' end and the cleanup in that order", release, end, cleanup)
	}
	if !strings.Contains(action[release:end], "if: ${{ always() && inputs.reach == 'aws-ssm' }}") {
		t.Errorf("the sessions' end does not run on every path of reach aws-ssm:\n%s", action[release:end])
	}
}
