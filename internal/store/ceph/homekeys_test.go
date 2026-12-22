package ceph

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/agentauth"
)

const listedCompute = "0123456789abcdef0123456789abcdef"

// ONLY A NAME OF ENTITY'S EXACT FORM, FOR THAT HOME, IS BILLET'S (#1279): every other key the cluster
// lists of it is foreign, whatever part of the form it has.
func TestAHomesListedKeysAreBilletsOnlyByTheirExactName(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	h := newTestHomes(t, f)
	name := h.Name(agentauth.Owner{Org: 9, User: 10})
	mine := h.Entity(name, listedCompute)
	foreign := []string{
		"admin",
		mine + "0",
		strings.TrimSuffix(mine, "f"),
		h.Entity(name, strings.ToUpper(listedCompute)),
		h.Entity(h.Name(agentauth.Owner{Org: 9, User: 11}), listedCompute),
		"billet-home-homes-other-" + name + "-" + listedCompute,
	}
	f.keys = map[string][]string{name: append([]string{mine}, foreign...)}

	got, err := h.HomeKeys(t.Context(), name)
	if err != nil {
		t.Fatalf("HomeKeys: %v", err)
	}

	if want := []HomeKey{{Compute: listedCompute, Entity: mine}}; !slices.Equal(got.Keys, want) {
		t.Errorf("billet's keys are %v, want %v", got.Keys, want)
	}

	if len(got.Foreign) != len(foreign) || !slices.Contains(got.Foreign, "admin") {
		t.Errorf("the foreign keys are %q, want the %d others", got.Foreign, len(foreign))
	}

	if want := h.WhereOf("3ca15a40-d93c-4e23-8289-ff75d0d39b85"); got.Where != want {
		t.Errorf("listed at %q, want %q", got.Where, want)
	}
}

// A LISTING THAT COULD NOT BE READ IS NEVER AN EMPTY ONE, and a refusal of the cap is said apart.
func TestAHomesListingThatCannotBeReadIsNoAnswer(t *testing.T) {
	t.Parallel()

	name := "h" + listedCompute
	list := "fs subvolume authorized_list homes " + name

	for label, tc := range map[string]struct {
		r          reply
		unlistable bool
	}{
		"refused": {reply{err: cacheExitError{code: exitEACCES, message: "EACCES"}}, true},
		"absent":  {reply{err: cacheExitError{code: exitENOENT, message: "ENOENT"}}, false},
		"null":    {reply{out: []byte("null")}, false},
		"nothing": {reply{}, false},
	} {
		f := newHomesFake()
		f.answer[list] = tc.r

		_, err := newTestHomes(t, f).HomeKeys(t.Context(), name)
		if err == nil || errors.Is(err, ErrKeysUnlistable) != tc.unlistable {
			t.Errorf("%s: %v, want an error, of the caps %v", label, err, tc.unlistable)
		}
	}
}

// THE HOMES LISTED ARE THE GROUP'S SUBVOLUMES NAMED AS HOMES, and a listing of another shape is refused.
func TestTheHomesAreListedByTheirNames(t *testing.T) {
	t.Parallel()

	a, b := "h"+strings.Repeat("a", 32), "h"+strings.Repeat("b", 32)
	f := newHomesFake()
	f.answer["fs subvolume ls homes --group_name billet"] = reply{out: []byte(`[{"name":"` + b +
		`"},{"name":"billet-generations"},{"name":"` + deploymentMarker + homesDeployment + `"},{"name":"` + a + `"},{"name":"h123"}]`)}

	got, err := newTestHomes(t, f).Claims(t.Context())
	if err != nil || !slices.Equal(got.Homes, []string{a, b}) || !got.Ours {
		t.Fatalf("Claims = %+v, %v, want the two homes in order", got, err)
	}

	for _, out := range []string{"null", "{}", `[{}]`, `[{"nom":"x"}]`, "", `[null]`,
		`[{"name":"` + a + `","name":"x"}]`, `[{"name":"x","Name":"` + a + `"}]`, "[{\"name\":\"\xff\"}]"} {
		f := newHomesFake()
		f.answer["fs subvolume ls homes --group_name billet"] = reply{out: []byte(out)}

		if got, err := newTestHomes(t, f).Claims(t.Context()); err == nil {
			t.Errorf("a listing of %q was read as %v", out, got)
		}
	}
}
