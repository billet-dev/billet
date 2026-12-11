package workspace

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// A BUILD'S REGISTRIES ARE HELD TO THE CEILING AS ITS LISTED HOSTS ARE (#1513): a full ceiling
// covers every one; one adding the package managers' hosts covers a registry all of whose hosts
// are among them and no other; a list covers one only by covering each of its hosts; and a
// refusal names the registry and the host it reaches.
func TestABuildsRegistriesAreHeldToTheCeiling(t *testing.T) {
	t.Parallel()

	ecr, _ := config.RegistryHosts(config.RegistryECRPublic)
	docker, _ := config.RegistryHosts(config.RegistryDockerHub)

	full := Network{Level: config.EgressFull}
	packages := Network{Level: config.EgressLimited, PackageManagers: true, Allow: []string{}}
	listsECR := Network{Allow: ecr}
	wildcard := Network{Allow: []string{"*.docker.com", "*.docker.io"}}
	lacking := Network{Allow: docker[:len(docker)-1]}
	none := Network{Level: config.EgressNone}

	for name, c := range map[string]struct {
		egress     []string
		registries []config.Registry
		ceiling    Network
		want       string
	}{
		"every registry under full":                  {nil, config.Registries(), full, ""},
		"docker hub under the package managers":      {nil, []config.Registry{config.RegistryDockerHub}, packages, ""},
		"ghcr and quay under the package managers":   {nil, []config.Registry{config.RegistryGHCR, config.RegistryQuay}, packages, ""},
		"ecr public under the package managers":      {nil, []config.Registry{config.RegistryECRPublic}, packages, "build.registries' ecr-public reaches public.ecr.aws, which server.workspaces.network.egress does not: allow it"},
		"ecr public under a list naming its hosts":   {nil, []config.Registry{config.RegistryECRPublic}, listsECR, ""},
		"docker hub under wildcards above its hosts": {nil, []config.Registry{config.RegistryDockerHub}, wildcard, ""},
		"docker hub under a list lacking one host":   {nil, []config.Registry{config.RegistryDockerHub}, lacking, "build.registries' docker-hub reaches " + docker[len(docker)-1] + ", which server.workspaces.network.egress does not: allow it, or turn on its package_managers"},
		"docker hub under none":                      {nil, []config.Registry{config.RegistryDockerHub}, none, "build.registries names docker-hub, and server.workspaces.network.egress's level none reaches no registry: set its level limited and allow the registry's hosts, or full"},
		"a list the ceiling lacks, with registries":  {[]string{"other.org"}, []config.Registry{config.RegistryDockerHub}, packages, `"other.org" reaches what`},
		"a registry that is none":                    {nil, []config.Registry{"mcr"}, wildcard, `"mcr", which is no registry`},
		"a registry that is none under full":         {nil, []config.Registry{"mcr"}, full, `"mcr", which is no registry`},
		"a registry that is none under none":         {nil, []config.Registry{"mcr"}, none, `"mcr", which is no registry`},
		"no registries under a list":                 {[]string{"registry-1.docker.io"}, nil, wildcard, ""},
	} {
		err := BuildWithin(c.egress, c.registries, "", false, c.ceiling)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: BuildWithin = %v, want nil", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: BuildWithin = %v, want a refusal saying %q", name, err, c.want)
		}
	}
}

// A REFUSAL OFFERS THE PACKAGE MANAGERS' COVER ONLY FOR A REGISTRY IT WOULD COVER: ECR Public's
// hosts are none of theirs, so its refusal says to allow the host and nothing else.
func TestARefusalOffersThePackageManagersOnlyWhereTheyCover(t *testing.T) {
	t.Parallel()

	other := Network{Allow: []string{"other.example"}}

	err := BuildWithin(nil, []config.Registry{config.RegistryECRPublic}, "", false, other)
	if err == nil || err.Error() != "build.registries' ecr-public reaches public.ecr.aws, which "+
		"server.workspaces.network.egress does not: allow it" {
		t.Errorf("ECR Public refused: %v", err)
	}

	err = BuildWithin(nil, []config.Registry{config.RegistryGHCR}, "", false, other)
	if err == nil || err.Error() != "build.registries' ghcr reaches ghcr.io, which server.workspaces.network.egress "+
		"does not: allow it, or turn on its package_managers" {
		t.Errorf("GHCR refused: %v", err)
	}
}

// THE PACKAGE MANAGERS' COVER IS A LIMITED CEILING'S: a configured network naming
// package_managers with a level that takes none covers no registry by it.
func TestThePackageManagersCoverIsALimitedCeilings(t *testing.T) {
	t.Parallel()

	err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, "", false,
		Network{Level: config.EgressNone, PackageManagers: true})
	if err == nil || !strings.Contains(err.Error(), "level none reaches no registry") {
		t.Fatalf("BuildWithin = %v, want docker hub refused under none", err)
	}
}

// A DENY LIST TAKES NOTHING FROM THE PACKAGE MANAGERS' COVER (#1454): a build's node refuses it the
// deny list as a workspace's does, so a registry those hosts hold is covered by them whatever the
// operator denies.
func TestADenyListLeavesThePackageManagersCover(t *testing.T) {
	t.Parallel()

	packages := Network{Level: config.EgressLimited, PackageManagers: true, Allow: []string{}}

	if err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, "", false, packages); err != nil {
		t.Fatalf("BuildWithin = %v, want docker hub covered by the package managers' hosts", err)
	}

	err := BuildWithin(nil, []config.Registry{config.RegistryDockerHub}, "", false, Network{Allow: []string{"other.example"}})
	if err == nil || err.Error() != "build.registries' docker-hub reaches registry-1.docker.io, which "+
		"server.workspaces.network.egress does not: allow it, or turn on its package_managers" {
		t.Errorf("no package managers: BuildWithin = %v, want docker hub refused offering them", err)
	}
}

// A BUILD'S OWN LEVEL IS HELD TO THE CEILING AS A WORKSPACE'S IS (#1454): full only under a full
// ceiling, the package managers' hosts only where the ceiling adds them or is full, and none or a
// list within any ceiling that allows it.
func TestABuildsLevelIsHeldToTheCeiling(t *testing.T) {
	t.Parallel()

	limited := Network{Level: config.EgressLimited, Allow: []string{"mirror.example"}}
	packages := Network{Level: config.EgressLimited, PackageManagers: true, Allow: []string{"mirror.example"}}
	full := Network{Level: config.EgressFull}

	for name, c := range map[string]struct {
		level    config.EgressLevel
		packages bool
		ceiling  Network
		want     string
	}{
		"full under limited":             {config.EgressFull, false, limited, "level full reaches further"},
		"full under full":                {config.EgressFull, false, full, ""},
		"packages under a list":          {config.EgressLimited, true, limited, "package_managers adds"},
		"packages under packages":        {config.EgressLimited, true, packages, ""},
		"packages under full":            {config.EgressLimited, true, full, ""},
		"none under limited":             {config.EgressNone, false, limited, ""},
		"limited, no packages, its list": {config.EgressLimited, false, limited, ""},
	} {
		var egress []string
		if c.level == config.EgressLimited {
			egress = []string{"mirror.example"}
		}

		err := BuildWithin(egress, nil, c.level, c.packages, c.ceiling)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: BuildWithin = %v, want it within", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: BuildWithin = %v, want refused saying %q", name, err, c.want)
		}
	}
}
