package node

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/provider"
)

// errOtherMachine is a job's name that another machine has, on a backend that cannot be asked for the job's own.
var errOtherMachine = errors.New("another machine has its name, and this backend finds machines by name alone")

// errOthersMachine is a job's name that the machine of another job held here has.
var errOthersMachine = errors.New("the machine of another job that this node holds has its name")

// ofAnother says whether machine is that of a job held here other than lease id's.
func (r *Runner) ofAnother(id, machine string) bool {
	if !r.provider.Kind().RunsOnHost() {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	for request, lease := range r.runningLease {
		if inst := r.running[request]; lease.ID != id && inst != nil && inst.ID == machine {
			return true
		}
	}

	for lease, c := range r.custody {
		if lease != id && c.instance == machine {
			return true
		}
	}

	return false
}

// machineLocked is the id of the machine of lease id that this process started or took over, empty where it knows none
// and in a cloud. IT NEVER CHANGES while the job is held: the lease gets one machine. The caller holds r.mu.
func (r *Runner) machineLocked(id string) string {
	if !r.provider.Kind().RunsOnHost() {
		return ""
	}

	for request, lease := range r.runningLease {
		if inst := r.running[request]; lease.ID == id && inst != nil {
			return inst.ID
		}
	}

	if c := r.custody[id]; c != nil {
		return c.instance
	}

	return ""
}

// bind makes inst the machine of c, which knew none: only its own launch can have started one under its name.
func (r *Runner) bind(c *custody, inst *provider.Instance) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if c.instance == "" {
		c.instance = inst.ID
	}
}

// findMachine asks the backend for the machine of name: BY ITS ID where this process knows it, since Docker renames a
// running container for whoever asks and then says that nothing has the old name, or answers with another that does
// (#2655). It is answered under the name billet gave it.
func (r *Runner) findMachine(ctx context.Context, name string) (*provider.Instance, bool, error) {
	id, ours := provider.LeaseOf(name)
	if !ours {
		return r.provider.Find(ctx, name)
	}

	r.mu.Lock()
	machine := r.machineLocked(id)
	r.mu.Unlock()

	if machine == "" || machine == name {
		inst, found, err := r.provider.Find(ctx, name)
		// ANOTHER HELD JOB'S, given this name by hand: nothing of this one, and never ended for it.
		if err == nil && found && inst != nil && r.ofAnother(id, inst.ID) {
			return nil, false, fmt.Errorf("node: look for %s: %w", name, errOthersMachine)
		}

		return inst, found, err
	}

	finder, ok := r.provider.(provider.MachineFinder)
	if !ok {
		inst, found, err := r.provider.Find(ctx, name)
		if err == nil && found && inst != nil && inst.ID != machine {
			return nil, false, fmt.Errorf("node: look for %s: %w", name, errOtherMachine)
		}

		return inst, found, err
	}

	inst, found, err := finder.FindMachine(ctx, machine)
	if err != nil || !found || inst == nil {
		return inst, found, err
	}

	return named(inst, name), true, nil
}

// byMachineLocked is what the backend listed, each held job's machine under the name billet gave it, whatever it is
// called now. One that has a held job's name and is not its machine is left out, for it is not that job: it is not
// reported, taken up or ended for it, and is an orphan like any other once the job is not held. The caller holds r.mu.
func (r *Runner) byMachineLocked(listed []*provider.Instance) []*provider.Instance {
	if !r.provider.Kind().RunsOnHost() {
		return listed
	}

	names := make(map[string]string, len(r.running)+len(r.custody))
	for _, inst := range r.running {
		if inst != nil {
			names[inst.ID] = inst.Name
		}
	}

	for _, c := range r.custody {
		if c.instance != "" {
			names[c.instance] = c.name
		}
	}

	out := make([]*provider.Instance, 0, len(listed))

	for _, inst := range listed {
		if name, known := names[inst.ID]; known {
			out = append(out, named(inst, name))

			continue
		}

		if id, ours := provider.LeaseOf(inst.Name); ours {
			if machine := r.machineLocked(id); machine != "" {
				r.log.Warn("another machine has the name of a job that this node holds; it is not that job, and is left "+
					"alone while the job is held", "name", inst.Name, "instance", inst.ID, "job_instance", machine)

				continue
			}

			// THE LIST IS WHERE ITS MACHINE IS FIRST SEEN, as one a failed launch left: known from here on, whatever it is
			// called when it is next asked about.
			if c := r.custody[id]; c != nil {
				c.instance = inst.ID
			}
		}

		out = append(out, inst)
	}

	return out
}

// named is inst under name, a copy where it has another.
func named(inst *provider.Instance, name string) *provider.Instance {
	if inst.Name == name {
		return inst
	}

	renamed := *inst
	renamed.Name = name

	return &renamed
}
