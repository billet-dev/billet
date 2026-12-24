//go:build linux

package efstunnel

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awssig"
)

// liveEnv is the live test's environment: a file system whose policy is billet's
// deny-only one and whose mount target this host reaches, two owners' access points on
// it, and owner A's credential, minted under a session policy naming A's access point
// alone (efshome.SessionPolicy), with the uid A's access point forces. Nothing here mints
// or creates anything; the run's driver does, and tears it down.
type liveEnv struct {
	fs, region, apA, apB string
	target               netip.Addr
	uidA                 int
	credA                awssig.Credentials
}

func readLiveEnv(t *testing.T) liveEnv {
	t.Helper()

	if os.Getenv("BILLET_EFS_TUNNEL_LIVE") != "1" {
		t.Skip("BILLET_EFS_TUNNEL_LIVE is not 1: no mount target is named")
	}

	if os.Geteuid() != 0 {
		t.Skip("a kernel NFS mount needs root")
	}

	get := func(name string) string {
		v := os.Getenv(name)
		if v == "" {
			t.Fatalf("%s is not set", name)
		}

		return v
	}

	target, err := netip.ParseAddr(get("BILLET_EFS_TARGET"))
	if err != nil {
		t.Fatalf("BILLET_EFS_TARGET: %v", err)
	}

	uid, err := strconv.Atoi(get("BILLET_EFS_UID_A"))
	if err != nil {
		t.Fatalf("BILLET_EFS_UID_A: %v", err)
	}

	return liveEnv{fs: get("BILLET_EFS_FS"), region: get("BILLET_EFS_REGION"), apA: get("BILLET_EFS_AP_A"),
		apB: get("BILLET_EFS_AP_B"), target: target, uidA: uid,
		credA: awssig.Credentials{AccessKeyID: get("BILLET_EFS_A_KEY_ID"),
			SecretAccessKey: get("BILLET_EFS_A_SECRET"), SessionToken: get("BILLET_EFS_A_TOKEN")}}
}

// liveTunnel serves a tunnel for id on a loopback port and returns the port. The kernel's
// client connects from a reserved port, as root, so the tunnel's own check stands.
func liveTunnel(t *testing.T, e liveEnv, id Identity, noAccessPoint bool) int {
	t.Helper()

	tun, err := New(id, []netip.Addr{e.target})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tun.noAccessPoint = noAccessPoint

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = tun.Serve(t.Context(), ln) }() //nolint:errcheck // it ends with the test, closed

	t.Cleanup(func() { _ = tun.Close() })

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("the listener is not TCP")
	}

	return addr.Port
}

// mountNFS mounts server:/ at a directory of its own with the kernel's NFS 4.1 client,
// through mount(2) with the options a mount helper would give it (no helper is needed, and
// none is installed on a host without nfs-common), in a process joined before this answers.
// A refusal is an answer; a mount that did not answer in 90 seconds proves nothing.
func mountNFS(t *testing.T, server string, port int) (mountSeen, string, error) {
	t.Helper()

	opts := fmt.Sprintf("vers=4.1,proto=tcp,port=%d,addr=%s,soft,timeo=100,retrans=1,rsize=1048576,"+
		"wsize=1048576", port, server)

	seen, err := mountInHelper(t.Context(), mountRequest{Source: server + ":/", Dir: t.TempDir(), FSType: "nfs4",
		Opts: opts}, 90*time.Second)

	return seen, opts, err
}

// AN OWNER'S HOME, MOUNTED THROUGH THE TUNNEL, IS THEIRS ALONE (#1176, #1178): through the
// tunnel under their own credential it mounts, its root is 0700 and owned by the uid their
// access point forces, and what is made there is made as that uid; their credential is
// refused on another owner's access point, a certificate naming no access point is
// refused, and a mount without TLS is refused.
func TestLiveAnOwnersHomeIsTheirsAlone(t *testing.T) {
	e := readLiveEnv(t)

	idA := Identity{FileSystem: e.fs, AccessPoint: e.apA, Region: e.region, Credentials: e.credA}

	// WHAT A MOUNT TARGET'S TLS IS, measured: its version, its certificate's names and the
	// root its chain verified to.
	t.Run("the mount target's TLS", func(t *testing.T) {
		tun, err := New(idA, []netip.Addr{e.target})
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = tun.Close() }()

		conn, err := tun.Dial(t.Context())
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}

		defer func() { _ = conn.Close() }()

		cs := conn.ConnectionState()
		leaf := cs.PeerCertificates[0]
		chain := cs.VerifiedChains[0]

		t.Logf("TLS %s, %s; certificate %q names %v; chain ends at %q, local address %s",
			tls.VersionName(cs.Version), tls.CipherSuiteName(cs.CipherSuite), leaf.Subject.CommonName,
			leaf.DNSNames, chain[len(chain)-1].Subject.CommonName, conn.LocalAddr())
	})

	// THE PROBE A NODE ANSWERS ITS PLANE WITH (#1184): under A's own credential the target
	// must answer the NULL call. Under the same credential naming B's access point, what
	// comes back is the measurement of what a probe proves: refused, and a reached target
	// says the credential was taken; reached, and a probe proves reach and TLS alone, which
	// is all billet check claims of it ("reached over TLS") until this says more.
	t.Run("the probe", func(t *testing.T) {
		probe := func(id Identity) string {
			t.Helper()

			tun, err := New(id, []netip.Addr{e.target})
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = tun.Close() }()

			got, err := tun.Probe(t.Context())
			if err != nil || len(got) != 1 {
				t.Fatalf("Probe: %v, %v", got, err)
			}

			return got[0].Reason
		}

		if reason := probe(idA); reason != "" {
			t.Fatalf("the probe under A's own credential on A's access point was not answered: %s", reason)
		}

		idB := idA
		idB.AccessPoint = e.apB

		// WHAT WAS SEEN, LITERALLY: only a TLS refusal or a NULL call answered otherwise than
		// with success is EFS deciding; a target not reached, or one that timed out, says
		// nothing about the credential, and the measurement is inconclusive.
		switch reason := probe(idB); reason {
		case "":
			t.Logf("MEASURED: EFS answers an NFS NULL call under A's credential naming B's access point; a probe " +
				"proves reach and TLS, not the credential")
		case ProbeTLS, ProbeRefused:
			t.Logf("MEASURED: under A's credential naming B's access point the probe ended at %q, having reached A's "+
				"own the same way just before; whether that is EFS refusing the credential is the stage it names",
				reason)
		default:
			t.Logf("INCONCLUSIVE: under A's credential naming B's access point the probe ended at %q, which says "+
				"nothing about the credential; measure again", reason)
		}
	})

	t.Run("their own home", func(t *testing.T) {
		seen, opts, err := mountNFS(t, "127.0.0.1", liveTunnel(t, e, idA, false))
		if err != nil || seen.Refused != "" {
			t.Fatalf("owner A's home did not mount through its tunnel: %v: %s (%s)", err, seen.Refused, opts)
		}

		if int(seen.RootUID) != e.uidA || seen.RootMode != 0o700 {
			t.Errorf("the home's root is uid %d mode %o, want uid %d mode 700", seen.RootUID, seen.RootMode, e.uidA)
		}

		if int(seen.MadeUID) != e.uidA {
			t.Errorf("a file made in the home is uid %d, want the forced uid %d", seen.MadeUID, e.uidA)
		}
	})

	refused := func(t *testing.T, what, server string, port int) {
		t.Helper()

		seen, opts, err := mountNFS(t, server, port)

		switch {
		case err != nil:
			// A REFUSAL IS AN ANSWER, NEVER A TIMEOUT: a mount that did not answer proves nothing.
			t.Fatalf("%s did not answer, which proves nothing: %v (%s)", what, err, opts)
		case seen.Refused == "":
			t.Fatalf("%s mounted", what)
		}

		t.Logf("%s was refused: %s (%s)", what, seen.Refused, opts)
	}

	t.Run("another owner's access point", func(t *testing.T) {
		idB := idA
		idB.AccessPoint = e.apB

		refused(t, "owner A's credential on owner B's access point", "127.0.0.1", liveTunnel(t, e, idB, false))
	})

	t.Run("no access point", func(t *testing.T) {
		refused(t, "a mount naming no access point", "127.0.0.1", liveTunnel(t, e, idA, true))
	})

	t.Run("no TLS", func(t *testing.T) {
		refused(t, "a mount without TLS", e.target.String(), Port)
	})
}
