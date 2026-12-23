package awspolicy

import (
	"reflect"
	"strings"
	"testing"
)

func anIdleStop() Inputs {
	return Inputs{NoCompute: true, Region: "us-west-2", IdleStop: &IdleStop{
		InstanceARN: "arn:aws:ec2:us-west-2:123456789012:instance/i-0abc", Account: "123456789012",
		Group: "dev-wake", Prefix: "dev", RoleARN: "arn:aws:iam::123456789012:role/dev-wake",
		DeadLetterARN: "arn:aws:sqs:us-west-2:123456789012:dev-wake-failed",
	}}
}

// AN IDLE STOP'S GRANT STOPS ONE HOST AND STARTS NOTHING, writes schedules under its own prefix alone,
// and passes the wake's role to Scheduler alone.
func TestAnIdleStopsGrantReachesItsOwnHostAlone(t *testing.T) {
	policy, err := anIdleStop().Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	want := []Statement{
		{Sid: "BilletIdleStopHost", Effect: "Allow", Action: []string{"ec2:StopInstances"},
			Resource: []string{"arn:aws:ec2:us-west-2:123456789012:instance/i-0abc"}},
		{Sid: "BilletIdleStopWake", Effect: "Allow", Action: []string{"scheduler:CreateSchedule",
			"scheduler:UpdateSchedule", "scheduler:GetSchedule", "scheduler:DeleteSchedule"},
			Resource: []string{"arn:aws:scheduler:us-west-2:123456789012:schedule/dev-wake/dev-*"}},
		{Sid: "BilletIdleStopPassWakeRole", Effect: "Allow", Action: []string{"iam:PassRole"},
			Resource:  []string{"arn:aws:iam::123456789012:role/dev-wake"},
			Condition: map[string]any{"StringEquals": map[string]any{"iam:PassedToService": "scheduler.amazonaws.com"}}},
		{Sid: "BilletIdleStopFailedWakes", Effect: "Allow", Action: []string{"sqs:ReceiveMessage", "sqs:DeleteMessage"},
			Resource: []string{"arn:aws:sqs:us-west-2:123456789012:dev-wake-failed"}},
	}

	if !reflect.DeepEqual(policy.Statement, want) {
		t.Errorf("the grant is\n%+v\nwant\n%+v", policy.Statement, want)
	}

	in := anIdleStop()
	in.IdleStop.DeadLetterARN = ""

	policy, err = in.Build()
	if err != nil || !reflect.DeepEqual(policy.Statement, want[:3]) {
		t.Errorf("with no dead-letter queue the grant is %+v, %v", policy.Statement, err)
	}
}

func TestAnIdleStopsGrantRefusesWhatWouldWidenIt(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Inputs)
		says   string
	}{
		"no region":            {func(in *Inputs) { in.Region = "" }, "needs the region"},
		"every instance":       {func(in *Inputs) { in.IdleStop.InstanceARN = "arn:aws:ec2:us-west-2:123456789012:instance/*" }, "wildcard"},
		"not an instance":      {func(in *Inputs) { in.IdleStop.InstanceARN = "arn:aws:ec2:us-west-2:123456789012:volume/vol-0" }, "idle stop instance"},
		"another region's":     {func(in *Inputs) { in.Region = "eu-west-1" }, "idle stop instance"},
		"any role":             {func(in *Inputs) { in.IdleStop.RoleARN = "*" }, "wildcard"},
		"not a role":           {func(in *Inputs) { in.IdleStop.RoleARN = "arn:aws:iam::123456789012:user/a" }, "idle stop wake role"},
		"an account's name":    {func(in *Inputs) { in.IdleStop.Account = "dev" }, "twelve digits"},
		"every group":          {func(in *Inputs) { in.IdleStop.Group = "*" }, "must be letters"},
		"no group":             {func(in *Inputs) { in.IdleStop.Group = "" }, "must be letters"},
		"no prefix":            {func(in *Inputs) { in.IdleStop.Prefix = "" }, "must be letters"},
		"a policy variable":    {func(in *Inputs) { in.IdleStop.Prefix = "${aws:username}" }, "must be letters"},
		"another's queue":      {func(in *Inputs) { in.IdleStop.DeadLetterARN = "arn:aws:sqs:eu-west-1:123456789012:q" }, "dead-letter"},
		"a topic, not a queue": {func(in *Inputs) { in.IdleStop.DeadLetterARN = "arn:aws:sns:us-west-2:123456789012:q" }, "dead-letter"},
	} {
		in := anIdleStop()
		tc.change(&in)

		if _, err := in.Build(); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Build = %v, want a refusal saying %q", name, err, tc.says)
		}
	}
}
