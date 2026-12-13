-- migration 152: home_removals
--
-- A PERSON'S HOME IS REMOVED ONLY THROUGH A RECORD OF ITS REMOVAL (#1465): an operator's
-- offboarding of an owner, named by GitHub's numeric organisation and user ids, removes the
-- owner's credential home (a CephFS subvolume, or an EFS access point's contents and the
-- access point). The record is written, in the transaction that admits it, only while the
-- owner has no workspace that is not destroyed or failed and no compute key to the home still
-- owed its revocation, and it stays `removing` until the home is proved gone, so a removal
-- whose backend could not tell is resumed by the next run rather than reported done, and a
-- home a start would make while it is open waits instead. One open removal an owner, by the
-- partial index. Its place is where its backend reaches the home as it was admitted (a CephFS
-- cluster by its fsid, volume and group), and it is proved done only there. An operator may
-- abandon an open removal the deployment can no longer carry out (its backend or cluster
-- changed), saying who; the home may remain. A finished or abandoned record is kept as the
-- removal's audit: who asked, when, and what became of it in billet's own words. The
-- owner's EFS uid stays given (efs_home_owners), so a later home of theirs never inherits
-- another's files.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE home_removals (
    id TEXT PRIMARY KEY NOT NULL CHECK (length(id) > 0),
    org_id INTEGER NOT NULL CHECK (org_id > 0),
    user_id INTEGER NOT NULL CHECK (user_id > 0),
    backend TEXT NOT NULL CHECK (backend IN ('cephfs', 'efs')),
    place TEXT NOT NULL CHECK (length(place) > 0 AND length(place) <= 512),
    requested_by TEXT NOT NULL CHECK (length(requested_by) > 0 AND length(requested_by) <= 256),
    requested_at TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('removing', 'removed', 'abandoned')),
    detail TEXT NOT NULL DEFAULT '' CHECK (length(detail) <= 512),
    finished_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX home_removals_open_idx ON home_removals(org_id, user_id) WHERE state = 'removing'
-- +billet:end

-- +billet:statement
CREATE INDEX home_removals_owner_idx ON home_removals(org_id, user_id, requested_at)
-- +billet:end
