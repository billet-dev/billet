package main

import "testing"

// THE SERVER'S HOST CAN STOP ITSELF IDLE (#2256): the control plane stops its host only through
// the exclusion serverHost hands it, which lends the backup its lock, so a host built without it
// would judge and stop nothing however the assembly is tested.
func TestTheServersHostLendsAnIdleStopItsExclusion(t *testing.T) {
	host := serverHost(processEnv(), "/etc/billet/billet.yaml", []byte("server: {}\n"))

	if host.IdleStopAccess == nil {
		t.Fatal("the server's host has no IdleStopAccess, so no idle stop takes its exclusion or backs up")
	}

	if host.ConfigPath != "/etc/billet/billet.yaml" || string(host.ConfigBody) != "server: {}\n" {
		t.Errorf("the server's host carries config %q (%q), want the file it was started from and its bytes",
			host.ConfigPath, host.ConfigBody)
	}
}
