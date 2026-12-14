package docker

import (
	"bytes"
	"crypto/sha256"
	_ "embed" // the seccomp profile a dev browser's container runs under
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// mobyDefaultProfile is Docker's own default seccomp profile, verbatim from moby/profiles at
// mobyProfilePin (Apache-2.0, its license beside it in devseccomp/LICENSE): the filter every
// container runs under unless told otherwise.
//
//go:embed devseccomp/default.json
var mobyDefaultProfile []byte

// The copy's provenance, which a test holds the embedded bytes to.
const (
	mobyProfilePin    = "9ee3204f0d0cfa19ca2c6a7b0fcf5a2b353954ae"
	mobyProfileSHA256 = "3320527d4568265ac97a077609b1bfd4cfd0d789eeb9239b7e094b1526675406"
)

// chromeNamespaceCalls are the calls Chrome's namespace sandbox makes, which Docker's default
// profile admits only to a container holding CAP_SYS_ADMIN: under it Chrome aborts making its
// namespaces, and with these four allowed and nothing else changed it runs each sandboxed process
// in user and PID namespaces of its own under its own seccomp filter, no capability added
// (Docker 29.9, Chrome 159, 2026-12-13).
var chromeNamespaceCalls = []string{"clone", "clone3", "unshare", "setns"}

// devBrowserProfile is the seccomp profile a dev browser's container runs under: Docker's default
// with one rule added, allowing chromeNamespaceCalls whatever the container's capabilities.
func devBrowserProfile() ([]byte, error) {
	// THE COPY IS THE PINNED ONE, or no profile is written.
	if sum := sha256.Sum256(mobyDefaultProfile); hex.EncodeToString(sum[:]) != mobyProfileSHA256 {
		return nil, fmt.Errorf("docker: the embedded seccomp profile is not moby/profiles' at %s", mobyProfilePin)
	}

	dec := json.NewDecoder(bytes.NewReader(mobyDefaultProfile))
	dec.UseNumber()

	var profile map[string]any
	if err := dec.Decode(&profile); err != nil {
		return nil, fmt.Errorf("docker: read Docker's default seccomp profile: %w", err)
	}

	calls, ok := profile["syscalls"].([]any)
	if !ok {
		return nil, fmt.Errorf("docker: Docker's default seccomp profile has no list of syscalls")
	}

	profile["syscalls"] = append(calls, map[string]any{
		"names":   chromeNamespaceCalls,
		"action":  "SCMP_ACT_ALLOW",
		"comment": "billet dev browsers: Chrome's namespace sandbox (#1031), added to moby/profiles' default at " + mobyProfilePin,
	})

	out, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("docker: write the dev browser's seccomp profile: %w", err)
	}

	return out, nil
}
