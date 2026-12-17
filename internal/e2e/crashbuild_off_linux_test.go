//go:build linux && !billetcrash

package e2e

// crashBuild says this test binary was built with the billetcrash tag; it was not, so its node
// never dies at a step and the crash matrix skips.
const crashBuild = false
