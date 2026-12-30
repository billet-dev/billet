package provider

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// UnprovedError is a List that answered for everything but the instances it names, whose record on the
// host is gone while their process is not proved ended (#2574). It comes WITH the instances the List did
// read.
//
// AN ERROR, SO A CALLER THAT DOES NOT ASK FOR IT READS A FAILED LIST and never a host that holds less than
// it does. One that can act on the rest takes both apart with SplitUnproved, and then has the names to
// account for.
type UnprovedError struct {
	// Why is why each could not be proved ended, by instance name.
	Why map[string]error
}

func (e *UnprovedError) Error() string {
	said := make([]string, 0, len(e.Why))
	for _, name := range slices.Sorted(maps.Keys(e.Why)) {
		said = append(said, fmt.Sprintf("%s: %v", name, e.Why[name]))
	}

	return "instances with no record left are not proved ended: " + strings.Join(said, "; ")
}

// Unwrap is every reason, so one is found by its sentinel.
func (e *UnprovedError) Unwrap() []error {
	all := make([]error, 0, len(e.Why))
	for _, name := range slices.Sorted(maps.Keys(e.Why)) {
		all = append(all, e.Why[name])
	}

	return all
}

// ErrMayRun is a backend's word that a machine may still run, where it has no record left to describe it by. Any other
// error of a Find is no answer at all.
var ErrMayRun = errors.New("a machine may still run")

// SplitUnproved takes a List's error apart: the instances it could not prove ended, by name, and any
// other failure, under which the List said nothing.
func SplitUnproved(err error) (map[string]error, error) {
	// THE ERROR ITSELF, NEVER ONE FOUND INSIDE ANOTHER: joined to a failure it is a failure's.
	if unproved, ok := err.(*UnprovedError); ok { //nolint:errorlint // a wrapped one is another failure's, see above
		return unproved.Why, nil
	}

	return nil, err
}
