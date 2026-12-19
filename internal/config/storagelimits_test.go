package config

import (
	"strings"
	"testing"
)

// THE STORAGE LIMITS ARE CHECKED AT LOAD (#516): neither negative, neither below the smallest
// checkout a node creates, and one owner's no more than everyone's; absent is no bound, and a
// deployment that sets either limits storage.
func TestTheStorageLimitsAreCheckedAtLoad(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		total, owner  ByteSize
		wantErr       string
		limitsStorage bool
	}{
		{"none", 0, 0, "", false},
		{"both, the owner's within", 2 * TiB, 256 * GiB, "", true},
		{"the deployment's alone", 2 * TiB, 0, "", true},
		{"an owner's alone", 0, 256 * GiB, "", true},
		{"the owner's equal to everyone's", 256 * GiB, 256 * GiB, "", true},
		{"negative", -1, 0, "max_storage must not be negative", false},
		{"below the smallest checkout", 512 * MiB, 0, "less than the smallest checkout", true},
		{"an owner's below the smallest checkout", 0, 512 * MiB, "max_storage_per_owner is 512MiB", true},
		{"the owner's more than everyone's", 256 * GiB, 512 * GiB, "is more than max_storage", true},
	} {
		w := &WorkspacesConfig{MaxStorage: tc.total, MaxStoragePerOwner: tc.owner}

		errs := StorageLimitErrors(w.MaxStorage, w.MaxStoragePerOwner)

		switch {
		case tc.wantErr == "" && len(errs) != 0:
			t.Errorf("%s: refused %v", tc.name, errs)
		case tc.wantErr != "" && (len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.wantErr)):
			t.Errorf("%s: answered %v, want one error saying %q", tc.name, errs, tc.wantErr)
		}

		if got := w.LimitsStorage(); got != tc.limitsStorage {
			t.Errorf("%s: LimitsStorage = %t, want %t", tc.name, got, tc.limitsStorage)
		}
	}

	if (*WorkspacesConfig)(nil).LimitsStorage() {
		t.Error("no server.workspaces limits storage")
	}
}

// THE STORAGE LIMITS ARE READ FROM billet.yaml BY THEIR KEYS, and validation reaches them.
func TestTheStorageLimitsAreReadFromTheirKeys(t *testing.T) {
	t.Parallel()

	c, err := ParseUnvalidated("storage.yaml",
		[]byte("server:\n  workspaces:\n    max_storage: 2TiB\n    max_storage_per_owner: 4TiB\n"))
	if err != nil {
		t.Fatalf("ParseUnvalidated: %v", err)
	}

	if c.Server == nil || c.Server.Workspaces == nil || c.Server.Workspaces.MaxStorage != 2*TiB ||
		c.Server.Workspaces.MaxStoragePerOwner != 4*TiB {
		t.Fatalf("read %+v", c.Server)
	}

	found := false

	for _, err := range c.validateWorkspaces() {
		if strings.Contains(err.Error(), "max_storage_per_owner (4TiB) is more than max_storage (2TiB)") {
			found = true
		}
	}

	if !found {
		t.Errorf("validation never refused an owner's limit past everyone's: %v", c.validateWorkspaces())
	}
}
