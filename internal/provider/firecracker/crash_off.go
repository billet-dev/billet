//go:build !billetcrash

package firecracker

// crashAt does nothing in a build without the billetcrash tag: no shipped node ever crashes
// at a step on purpose.
func crashAt(crashStep) {}
