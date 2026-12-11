package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// suspensionsSchema versions the answer `billet node suspensions` prints.
const suspensionsSchema = 1

// The verdicts, a closed vocabulary. A reader treats anything but clear, including no answer, as a
// hold: the zero value holds.
const (
	suspensionsUnknown  = "unknown"
	suspensionsClear    = "clear"
	suspensionsStranded = "stranded"
)

// suspensionsAnswer is what the command prints.
type suspensionsAnswer struct {
	Schema   int                  `json:"schema"`
	Verdict  string               `json:"verdict"`
	Held     int                  `json:"held"`
	Stranded []strandedSuspension `json:"stranded,omitempty"`
	Why      string               `json:"why,omitempty"`
}

// strandedSuspension is one generation the candidate Firecracker would strand, and why.
type strandedSuspension struct {
	Workspace  string `json:"workspace"`
	Generation string `json:"generation"`
	Why        string `json:"why"`
}

// NodeSuspensions is `billet node suspensions`: whether the suspended workspaces this node holds could
// still resume once the Firecracker binary at --firecracker is the one its node runs (#514 (e)).
//
// THE ANSWER IS clear ONLY WHEN IT IS PROVED: the configuration loads, and every generation under its
// node's state directory was read whole and was captured under that very build, or it holds none.
// Anything unread, and a capture still in flight, is unknown, never clear. The host role asks it on every
// converge of a Firecracker host, before it links Firecracker onto PATH, and refuses a stranded or unknown
// answer unless the inventory says to go on; it reads the node's own records, never the plane, so a host
// whose control plane is down is still answered.
func NodeSuspensions(_ context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node suspensions", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)
	vmm := flags.String("firecracker", "", "the Firecracker binary about to be the node's (required)")
	asJSON := flags.Bool("json", false, "print the answer as JSON (the only form)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if !*asJSON {
		return errors.New("billet node suspensions: pass --json; the answer is for the role that converges a node")
	}

	if *vmm == "" {
		return errors.New("billet node suspensions: --firecracker is required")
	}

	out, err := json.Marshal(judgeSuspensions(*cfgPath, *vmm))
	if err != nil {
		return fmt.Errorf("billet node suspensions: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%s\n", out)

	return err
}

// judgeSuspensions decides the answer.
func judgeSuspensions(cfgPath, vmm string) suspensionsAnswer {
	answer := suspensionsAnswer{Schema: suspensionsSchema, Verdict: suspensionsUnknown}

	cfg, err := config.Load(cfgPath)

	switch {
	case err != nil:
		answer.Why = fmt.Sprintf("the configuration: %v", err)

		return answer
	case cfg.Node == nil:
		answer.Why = cfgPath + " has no node section"

		return answer
	}

	// A NODE OF ANOTHER PROVIDER RUNS NO JAIL, and its configuration names no chroot base.
	chrootBase := ""
	if fc := cfg.Node.Firecracker; fc != nil {
		chrootBase = fc.ChrootBase
	}

	drift, err := firecracker.StrandedByVMM(firecracker.GenerationsDir(cfg.Node.StateDir), chrootBase, vmm)
	answer.Held = len(drift.Held)

	if err != nil {
		answer.Why = err.Error()

		return answer
	}

	if len(drift.Stranded) == 0 {
		answer.Verdict = suspensionsClear

		return answer
	}

	answer.Verdict = suspensionsStranded

	for i := range drift.Stranded {
		answer.Stranded = append(answer.Stranded, strandedSuspension{Workspace: drift.Stranded[i].Workspace,
			Generation: drift.Stranded[i].Generation, Why: drift.Why[i]})
	}

	return answer
}
