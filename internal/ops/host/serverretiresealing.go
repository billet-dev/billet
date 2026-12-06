package host

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
)

// retireReasonSealing refuses a retirement that would leave a sealing key values wait
// on held by the retiring host alone (#1531).
const retireReasonSealing = "sealing"

// judgeSealingKeys refuses the retirement while a key the ledger registers as a file,
// that values wait on (app.WaitedOn, as a backup judges them) and that this host holds
// as the ledger recorded it, or cannot tell whether it does, is not proved held by the
// survivor at the ledger's fingerprint. The survivor's word is the sealing member of
// its own `rollout status --json` (statusSealing), evidence it gathered as the
// ledger's owner; this host judges it against its own read of the registry. A key
// this host proves it does not hold is not this retirement's to keep, and is said in
// unheld rather than refused. It is the request's last judgement, so nothing is read
// between it and the intent but what the request writes.
func judgeSealingKeys(ctx context.Context, db *state.DB, in *retireInput, cfg *config.Config, identity string) (
	[]string, *retireRefusal,
) {
	records, _, err := db.SealingKeys(ctx)
	if err != nil {
		return nil, retireUnknown(retireReasonLedger, "read the ledger's sealing keys: "+err.Error(), "")
	}

	waited := map[string]string{}

	for _, k := range app.KeysOfRecords(records) {
		if k.Provider == alloc.SealingLocal && app.WaitedOn(k) {
			waited[k.ID] = k.Fingerprint
		}
	}

	if len(waited) == 0 {
		return nil, nil
	}

	// UNDER THE STORE IDENTITY BACKEND THIS HOST USES NO KEY FILE, so it holds none of
	// them, whatever files were left behind.
	var (
		protect []string
		unheld  []string
	)

	if app.SealingKeysHere(cfg) == nil {
		for _, e := range app.SealingFilesHeld(records, cfg.Server.IdentityDir, identity) {
			fp, ok := waited[e.ID]

			switch {
			case !ok:
			case e.Unread != nil, e.Fingerprint == fp:
				protect = append(protect, e.ID)
			default:
				unheld = append(unheld, e.ID)
			}
		}
	} else {
		for id := range waited {
			unheld = append(unheld, id)
		}
	}

	slices.Sort(protect)
	slices.Sort(unheld)

	if len(protect) == 0 {
		return unheld, nil
	}

	held, r := survivorSealing(in)
	if r != nil {
		return nil, r
	}

	var lacking, untold []string

	for _, id := range protect {
		v, ok := held[id]

		switch fp, isString := v.(string); {
		case !ok:
			untold = append(untold, id+" (the survivor's report names no such key, so it read the registry before it)")
		case isString && fp == waited[id]:
		case isString:
			lacking = append(lacking, id+" (the survivor holds another key under its id)")
		case v == nil:
			lacking = append(lacking, id+" (no file on the survivor holds it)")
		default:
			untold = append(untold, id+" (the survivor could not read its file: "+unknownWhy(v)+")")
		}
	}

	next := "export the keys here (`billet sealing key export --to <dir>`), import them on " + in.Survivor.Host +
		" (`billet sealing key import --from <dir>`), and request the retirement again"

	switch {
	case len(lacking) > 0:
		return nil, retireRefuse(retireReasonSealing, fmt.Sprintf("values are sealed under keys this host holds and "+
			"the survivor does not: %s%s. Retired, this host's archive would hold the only copy",
			strings.Join(lacking, ", "), alsoUntold(untold)), next)
	case len(untold) > 0:
		return nil, retireUnknown(retireReasonSealing, "whether the survivor holds keys values are sealed under, "+
			"which this host holds, could not be told: "+strings.Join(untold, ", "), next)
	}

	return unheld, nil
}

// survivorSealing is the survivor's key files by id: a fingerprint string, nil for a
// key no file holds, or the producer's unknown. A report with no sealing member is a
// billet older than #1531's, which could-not-tell refuses only where a key is at stake.
func survivorSealing(in *retireInput) (map[string]any, *retireRefusal) {
	who := in.Survivor.Host
	unknown := func(why string) (map[string]any, *retireRefusal) {
		return nil, retireUnknown(retireReasonSealing, "whether the survivor holds the keys values are sealed under "+
			"could not be told: "+why, "upgrade billet on "+who+", whose `rollout status --json` then says which key "+
			"files it holds, and request the retirement again")
	}

	v, st, why := in.Survivor.status.get("sealing", "keys")

	switch st {
	case fieldUnknown:
		return unknown(who + " could not say: " + why)
	case fieldAbsent, fieldNull:
		return unknown("the report of " + who + " carries no sealing.keys")
	}

	list, ok := v.([]any)
	if !ok {
		return unknown("the report of " + who + " carries a sealing.keys that is not a list")
	}

	out := map[string]any{}

	for _, e := range list {
		k, ok := e.(map[string]any)
		id, isString := k["id"].(string)

		if !ok || !isString || id == "" {
			return unknown("the report of " + who + " carries a sealing key that names no id")
		}

		if _, seen := out[id]; seen {
			return unknown("the report of " + who + " names key " + id + " twice")
		}

		fp, present := k["fingerprint"]
		if !present {
			return unknown("the report of " + who + " carries no fingerprint for key " + id)
		}

		out[id] = fp
	}

	return out, nil
}

// unknownWhy is the producer's why of an {"unknown": why} value, or a word for a value
// that is not one.
func unknownWhy(v any) string {
	if m, ok := v.(map[string]any); ok {
		if why, ok := unknownMember(m); ok {
			return why
		}
	}

	return "an answer that is no fingerprint"
}

// warnUnheldKeys says on standard error which keys values wait on this host does not
// hold: the retirement does not refuse for them, and whatever is sealed under them
// opens on no controller that lacks them too.
func warnUnheldKeys(env cli.Env, unheld []string) {
	if len(unheld) == 0 {
		return
	}

	fmt.Fprintf(env.Stderr, "billet: values are sealed under keys this host does not hold (%s); the retirement "+
		"loses none of them, and any controller without them opens nothing sealed under them: `billet check` on "+
		"each controller says which it holds\n", strings.Join(unheld, ", "))
}

func alsoUntold(untold []string) string {
	if len(untold) == 0 {
		return ""
	}

	return "; and whether it holds " + strings.Join(untold, ", ") + " could not be told"
}
