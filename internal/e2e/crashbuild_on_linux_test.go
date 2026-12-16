//go:build linux && billetcrash

package e2e

// crashBuild says this test binary was built with the billetcrash tag, whose node dies at the
// step BILLET_CRASH_AT names.
const crashBuild = true
