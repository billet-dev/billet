package awspolicy

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/billet-dev/billet/internal/awsinstance"
	"github.com/billet-dev/billet/internal/awsscheduler"
	"github.com/billet-dev/billet/internal/awssqs"
	"github.com/billet-dev/billet/internal/config"
)

// IdleStop describes what a browser deployment's control plane stops its own host with and is woken
// by (server.idle_stop.wake, #2256). It may stop that one instance and never start it, which is the
// wake's role's alone, and it may write schedules only under its own prefix in its own group.
type IdleStop struct {
	// InstanceARN is the host's own instance.
	InstanceARN string
	// Account, Group and Prefix are where its one-time schedules are written.
	Account, Group, Prefix string
	// RoleARN is the role Scheduler assumes to start the instance, passed to Scheduler alone.
	RoleARN string
	// DeadLetterARN is the queue a wake that kept failing lands in, which the control plane reads;
	// empty for none.
	DeadLetterARN string
}

var (
	accountID        = regexp.MustCompile(`^[0-9]{12}$`)
	scheduleNamePart = regexp.MustCompile(`^[0-9a-zA-Z_.-]+$`)
)

// idleStopStatements are the statements an idle stop needs.
func idleStopStatements(partition, suffix, region string, s IdleStop) ([]Statement, error) {
	if region == "" {
		return nil, errors.New("awspolicy: an idle stop's grant needs the region its host is in")
	}

	if err := requireARN(s.InstanceARN, "ec2", "instance/", partition, region); err != nil {
		return nil, fmt.Errorf("idle stop instance: %w", err)
	}

	if err := requireARN(s.RoleARN, "iam", "role/", partition, ""); err != nil {
		return nil, fmt.Errorf("idle stop wake role: %w", err)
	}

	if !accountID.MatchString(s.Account) {
		return nil, fmt.Errorf("awspolicy: idle stop account %q is not twelve digits", s.Account)
	}

	if !scheduleNamePart.MatchString(s.Group) || !scheduleNamePart.MatchString(s.Prefix) {
		return nil, fmt.Errorf("awspolicy: idle stop schedules are named under group %q and prefix %q, each of which "+
			"must be letters, digits, '_', '.' and '-'", s.Group, s.Prefix)
	}

	stmts := []Statement{
		{
			Sid: "BilletIdleStopHost", Effect: "Allow",
			Action: awsinstance.IAMActions(), Resource: []string{s.InstanceARN},
		},
		{
			Sid: "BilletIdleStopWake", Effect: "Allow",
			// WHAT THE STOPPER CALLS: it writes each wake once, under a name of its own, and changes none.
			Action: []string{awsscheduler.ActionCreate, awsscheduler.ActionGet, awsscheduler.ActionDelete},
			// ONE '?' FOR EACH DIGIT of the stop's time that ends every name it writes, so in a shared group
			// a deployment "dev" reaches none of "dev-2"'s.
			Resource: []string{fmt.Sprintf("arn:%s:scheduler:%s:%s:schedule/%s/%s-%s", partition, region, s.Account,
				s.Group, s.Prefix, strings.Repeat("?", config.IdleWakeSuffixLen-1))},
		},
		{
			Sid: "BilletIdleStopPassWakeRole", Effect: "Allow",
			Action: []string{"iam:PassRole"}, Resource: []string{s.RoleARN},
			Condition: map[string]any{
				"StringEquals": map[string]any{"iam:PassedToService": "scheduler." + suffix},
			},
		},
	}

	if s.DeadLetterARN != "" {
		if err := requireARN(s.DeadLetterARN, "sqs", "", partition, region); err != nil {
			return nil, fmt.Errorf("idle stop dead-letter queue: %w", err)
		}

		stmts = append(stmts, Statement{
			Sid: "BilletIdleStopFailedWakes", Effect: "Allow",
			Action: awssqs.IAMActions(), Resource: []string{s.DeadLetterARN},
		})
	}

	return stmts, nil
}
