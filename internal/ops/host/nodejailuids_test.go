package host

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/jailuid"
)

const jailUIDsDeployment = "0123456789abcdef0123456789abcdef"

func jailUIDsBase(t *testing.T) jailuid.Base {
	t.Helper()

	b, err := jailuid.BaseOf(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func jailUIDsEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: &bytes.Buffer{}}, &out
}

// `billet node jail-uids` PRINTS THE HOST'S REGISTRY, and says when it holds nothing.
func TestJailUIDsPrintsTheRegistry(t *testing.T) {
	t.Parallel()

	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

	env, out := jailUIDsEnv()
	if err := nodeJailUIDs(env, nil, reg, nil); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out.String(), "no deployment registers jail uids") {
		t.Errorf("an empty registry printed %q", out)
	}

	if err := reg.Register(jailUIDsDeployment, jailuid.Range{Min: 900000, Count: 1024}, jailUIDsBase(t),
		func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	env, out = jailUIDsEnv()
	if err := nodeJailUIDs(env, nil, reg, nil); err != nil {
		t.Fatal(err)
	}

	if got, want := out.String(), jailUIDsDeployment+" 900000-901023 /"; !strings.HasPrefix(got, want) ||
		strings.Count(got, "\n") != 1 {
		t.Errorf("printed %q, want one line beginning %q and naming its base", got, want)
	}
}

// `forget` REMOVES A REGISTRATION ONLY ON THE PROOF ITS RANGE IS UNUSED: a uid in use keeps it,
// said, and a deployment with none, or no deployment named, is refused.
func TestJailUIDsForgetActsOnlyOnProof(t *testing.T) {
	t.Parallel()

	reg := jailuid.Registry{Dir: filepath.Join(t.TempDir(), "jail-uids")}

	if err := reg.Register(jailUIDsDeployment, jailuid.Range{Min: 900000, Count: 1024}, jailUIDsBase(t),
		func(jailuid.Range) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}

	inUse := errors.New("processes run as uids in it: 4242 as 900007")

	env, _ := jailUIDsEnv()
	if err := nodeJailUIDs(env, []string{"forget", jailUIDsDeployment}, reg,
		func(jailuid.Range, jailuid.Base) error { return inUse }); !errors.Is(err, inUse) {
		t.Fatalf("forget with a uid in use = %v, want refused naming it", err)
	}

	if entries, err := reg.Read(); err != nil || len(entries) != 1 {
		t.Fatalf("a refused forget changed the registry: %+v, %v", entries, err)
	}

	for _, args := range [][]string{{"forget"}, {"forget", "fedcba9876543210fedcba9876543210"}, {"forget", "a", "b"}} {
		env, _ := jailUIDsEnv()
		if err := nodeJailUIDs(env, args, reg, func(jailuid.Range, jailuid.Base) error { return nil }); err == nil {
			t.Errorf("%q was not refused", args)
		}
	}

	env, out := jailUIDsEnv()
	if err := nodeJailUIDs(env, []string{"forget", jailUIDsDeployment}, reg,
		func(jailuid.Range, jailuid.Base) error { return nil }); err != nil {
		t.Fatalf("forget on proof: %v", err)
	}

	if !strings.Contains(out.String(), "forgot deployment "+jailUIDsDeployment) {
		t.Errorf("printed %q", out)
	}

	if entries, err := reg.Read(); err != nil || len(entries) != 0 {
		t.Fatalf("Read after forget = %+v, %v", entries, err)
	}
}
