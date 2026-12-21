package host

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// PrintUnheldSealingKeys is billet status's word on the sealing keys values wait on that
// this host proves it does not hold (#1599): a key file absent from its identity directory
// opens nothing sealed under it here, and where no other controller holds it either,
// nothing opens anywhere until it is imported from an archive. Non-fatal, as billet
// check's is: a control plane runs without its keys, and only the values wait. A file it
// could not read is said as could-not-tell, never as absent; a host keeping no key files
// (the store identity backend) and a ledger bound to no deployment say nothing here, as
// billet check says them.
func PrintUnheldSealingKeys(ctx context.Context, env cli.Env, cfg *config.Config, db *state.DB) {
	if cfg == nil || cfg.Server == nil || app.SealingKeysHere(cfg) != nil {
		return
	}

	deployment, found, err := state.PeekServerDeploymentID(cfg.Server.IdentityDir, cfg.Server.DeploymentID)
	if err != nil || !found {
		return
	}

	records, _, err := db.SealingKeys(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "secrets  could not read the ledger's sealing keys: %v\n", err)

		return
	}

	waited, recorded := map[string]bool{}, map[string]string{}
	keys := app.KeysOfRecords(records)

	for i := range keys {
		waited[keys[i].ID], recorded[keys[i].ID] = app.WaitedOn(keys[i]), keys[i].Fingerprint
	}

	for _, e := range app.SealingFilesHeld(records, cfg.Server.IdentityDir, deployment) {
		switch {
		case !waited[e.ID]:
		case e.Unread == nil && !e.Absent && e.Fingerprint != recorded[e.ID]:
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s, which values wait on, is not the key this host's file holds "+
				"under its id (the file holds another): nothing sealed under it opens here; move the file aside and "+
				"`billet sealing key import --from <archive>`\n", e.ID)
		case e.Unread != nil:
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s, which values wait on, could not be read here, so whether "+
				"what is sealed under it opens is not known: %v\n", e.ID, e.Unread)
		case e.Absent:
			fmt.Fprintf(env.Stdout, "secrets  WARN key %s, which values wait on, is not held on this host: nothing "+
				"sealed under it opens here, and nowhere unless another controller holds it; `billet sealing key "+
				"import --from <archive>` puts it back\n", e.ID)
		}
	}
}
