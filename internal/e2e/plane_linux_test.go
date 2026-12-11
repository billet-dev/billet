//go:build linux

package e2e

import "github.com/billet-dev/billet/internal/schedulectl"

// withScheduleSteering steers the stack's schedule controller with opts: the real tests'
// alone, which run on Linux, so no other platform's build holds an option nothing calls.
func withScheduleSteering(opts ...schedulectl.Option) stackOpt {
	return func(c *stackConfig) { c.schedules = append(c.schedules, opts...) }
}
