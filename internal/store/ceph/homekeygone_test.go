package ceph

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	keyFSID   = "3ca15a40-d93c-4e23-8289-ff75d0d39b85"
	keyPlace  = "cephfs " + keyFSID + " homes/billet"
	keyHome   = "h0123456789abcdef0123456789abcdef"
	keyEntity = "billet-home-homes-billet-" + keyHome + "-" + homeCompute
)

func testKeyReader(t *testing.T, f *homesFake) *HomeKeyReader {
	t.Helper()

	r, err := NewHomeKeyReader("/old/site.conf", "admin", "/old/admin.keyring",
		HomeKeyReaderOption(withHomesRunner(f.run)))
	if err != nil {
		t.Fatalf("NewHomeKeyReader: %v", err)
	}

	return r
}

// A HOME'S KEY IS GONE ONLY ON ENOENT FROM THE CLUSTER IT WAS GIVEN ON (#1280): asked through the conf, identity and
// keyring its operator named and that cluster's own monitors, and answered nothing for anything else.
func TestAHomeKeyIsGoneOnlyOnItsOwnClustersENOENT(t *testing.T) {
	t.Parallel()

	fail := func(code int) reply { return reply{err: cacheExitError{code: code, message: "Error " + homeKey}} }

	for name, tc := range map[string]struct {
		answer                 reply
		place, entity, compute string
		is                     error
		says                   string
		asked                  bool
	}{
		"gone":            {answer: fail(exitENOENT), asked: true},
		"there":           {answer: reply{out: []byte(homeKey)}, is: ErrHomeKeyThere, asked: true},
		"timed out":       {answer: fail(110), says: "could not tell", asked: true},
		"refused":         {answer: fail(exitEACCES), says: "could not tell", asked: true},
		"another cluster": {place: strings.Replace(keyPlace, "3ca1", "0b7e", 1), is: ErrAnotherCluster},
		"no place":        {place: "efs fs-1", says: "names no cluster"},
		"a volume dashed": {place: "cephfs " + keyFSID + " ho-mes/billet", says: "names no cluster"},
		"another group":   {place: "cephfs " + keyFSID + " homes/other", says: "is not the key of"},
		"another compute": {compute: strings.Repeat("f", 32), says: "is not the key of"},
		"not a compute":   {compute: "c1", is: ErrNotACompute},
		"another's name":  {entity: "admin", says: "is not the key of"},
		"no prefix":       {entity: keyHome + "-" + homeCompute, says: "is not the key of"},
		"no home":         {entity: "billet-home-homes-billet--" + homeCompute, says: "is not the key of"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newHomesFake()
			f.answer["auth get client."+keyEntity] = tc.answer
			r := testKeyReader(t, f)

			ctx, fsid, err := r.Pin(t.Context())
			if err != nil || fsid != keyFSID {
				t.Fatalf("Pin = %q, %v, want %s", fsid, err, keyFSID)
			}

			or := func(s, d string) string {
				if s == "" {
					return d
				}

				return s
			}

			err = r.Gone(ctx, or(tc.place, keyPlace), or(tc.entity, keyEntity), or(tc.compute, homeCompute))

			switch {
			case tc.is == nil && tc.says == "":
				if err != nil {
					t.Fatalf("Gone = %v, want the key proved gone", err)
				}
			case err == nil, tc.is != nil && !errors.Is(err, tc.is), !strings.Contains(err.Error(), tc.says):
				t.Fatalf("Gone = %v, want %v saying %q", err, tc.is, tc.says)
			}

			f.mu.Lock()
			defer f.mu.Unlock()

			last := f.calls[len(f.calls)-1]
			if got := slices.Contains(last, "client."+keyEntity); got != tc.asked {
				t.Fatalf("the cluster was asked for the key: %t, want %t (%q)", got, tc.asked, last)
			}

			if joined := strings.Join(last, " "); tc.asked && (last[0] != "-m" || !strings.Contains(joined,
				"--id admin --conf /old/site.conf --keyring /old/admin.keyring")) {
				t.Errorf("asked %q, want the operator's conf, identity and keyring at the pinned monitors", last)
			}
		})
	}
}

// A QUESTION WITH NO CLUSTER READ FIRST IS REFUSED, and a reader naming no conf or identity is never built, since the
// ceph client would take whatever cluster this host is on.
func TestAHomeKeyIsAskedOnlyOfANamedCluster(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	f.revoked = true

	if err := testKeyReader(t, f).Gone(t.Context(), keyPlace, keyEntity, homeCompute); err == nil ||
		len(f.commands()) != 0 {
		t.Errorf("an unpinned question answered %v after %q", err, f.commands())
	}

	for _, c := range [][2]string{{"", "admin"}, {"/c", ""}, {"/c", "client.admin"}} {
		if _, err := NewHomeKeyReader(c[0], c[1], "", HomeKeyReaderOption(withHomesRunner(f.run))); err == nil ||
			!strings.Contains(err.Error(), "named by its ceph.conf") {
			t.Errorf("a reader of conf %q as %q was built: %v", c[0], c[1], err)
		}
	}
}
