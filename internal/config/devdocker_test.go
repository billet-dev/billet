package config

import (
	"slices"
	"strings"
	"testing"
)

// THE DEV-DOCKER BACKEND CANNOT BE NAMED IN A FILE, ANYWHERE A FILE COULD NAME ONE (#1031): it is
// a developer's local containers, which only `billet dev browsers` builds, in code. Each site is
// refused on its own, as what it is, never as an unknown provider.
func TestTheDevDockerBackendIsRefusedEverywhereAFileCouldNameIt(t *testing.T) {
	const clause = "built by `billet dev browsers` alone, and cannot be named in a configuration"

	for name, body := range map[string]string{
		"node.provider": strings.Replace(validConfig,
			"  provider: firecracker\n  state_dir", "  provider: dev-docker\n  state_dir", 1),
		"tiers[].provider": strings.Replace(validConfig,
			"    provider: firecracker\n    vcpu: 8", "    provider: dev-docker\n    vcpu: 8", 1),
		"tiers[].providers": strings.Replace(validConfig,
			"    provider: firecracker\n    vcpu: 8", "    providers: [firecracker, dev-docker]\n    vcpu: 8", 1),
		"tiers[].launch": strings.Replace(validConfig,
			"    provider: firecracker\n    vcpu: 8\n    memory: 32GiB\n    shm: 1GiB\n    image: ubuntu-2404-x64\n",
			"    providers: [firecracker, docker]\n    vcpu: 8\n    memory: 32GiB\n    shm: 1GiB\n"+
				"    launch:\n      firecracker: {image: ubuntu-2404-x64}\n"+
				"      docker: {image: ghcr.io/actions/actions-runner:latest}\n"+
				"      dev-docker: {image: dev}\n", 1),
		"nodes[].provider": validConfig + nodesSection("    provider: dev-docker\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(body, "dev-docker") {
				t.Fatal("the substitution matched nothing, so this case would test the valid config")
			}

			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatal("Load accepted a configuration naming the dev-docker backend")
			}

			if !strings.Contains(err.Error(), clause) {
				t.Errorf("the refusal does not say why the backend cannot be named: %v", err)
			}

			if strings.Contains(err.Error(), "is not one of") || strings.Contains(err.Error(), "fabricates completions") {
				t.Errorf("the dev-docker backend was refused as something it is not: %v", err)
			}
		})
	}
}

// THE KIND IS IMPLEMENTED, ON THIS HOST, AND RUNS NO JOB: a dev node's capacity is the host's and
// its sessions are workspace computes charged to it, and no tier may name it.
func TestTheDevDockerBackendIsAHostBackedKindThatRunsNoJob(t *testing.T) {
	t.Parallel()

	p := ProviderDevDocker

	switch {
	case !p.Valid():
		t.Error("the dev-docker kind is not valid, so `billet dev browsers` could not register its node")
	case !p.RunsOnHost() || !p.HoldsWorkspaceComputes():
		t.Error("the dev-docker kind is not host-backed, so its sessions would be charged nowhere")
	case p.RunsJobs() || p.BuysShapes():
		t.Error("the dev-docker kind runs jobs, so a tier could be placed on a developer's containers")
	case !p.DevOnly() || p.TestOnly():
		t.Error("the dev-docker kind is not dev-only, so nothing would refuse it in a file as what it is")
	case slices.Contains(RemoteProviders(), p):
		t.Errorf("RemoteProviders lists the dev-docker kind: %v", RemoteProviders())
	}

	for _, k := range allProviders {
		if k != ProviderDevDocker && k.DevOnly() {
			t.Errorf("%s is reported as dev-only, so a real deployment naming it would be refused", k)
		}
	}
}
