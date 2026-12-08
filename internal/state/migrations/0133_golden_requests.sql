-- migration 133: golden_requests
--
-- A PERSON'S REQUEST FOR A REPOSITORY'S FIRST GOLDEN (#1588). A repository with no golden of its
-- own starts its workspaces from the deployment's base golden; a person GitHub proves, by ids,
-- may write it asks for one, and an operator approves or refuses the request, or the operator's
-- own pre-approval (server.workspaces.goldens.pre_approved) approves it. An approved request is
-- an operator's build, admitted as `billet workspaces goldens build` is.
--
-- requested_by_id and requested_by are the requester by GitHub's id and the login GitHub gave
-- for it then; note is their own words, at most 512 bytes, which billet never reads and always
-- prints quoted. state is requested (recorded, not yet decided), building (approved, its golden
-- recorded with this move in one transaction, golden_id), built (its golden published), failed
-- (its golden failed, or ended before it published), refused (an operator, or admission for a
-- pre-approval, said no, detail) or cancelled (its requester withdrew it): a closed set in Go
-- (workspace.GoldenRequestState), not a CHECK, for the reason migration 35 gives. image, vcpu,
-- memory and network are what it was approved to build with. ONE OPEN A REPOSITORY, by the
-- partial unique index: a second request while one is requested or building answers the one
-- pending.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE golden_requests (
    id TEXT PRIMARY KEY NOT NULL,
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    scope TEXT NOT NULL,
    organisation_id INTEGER NOT NULL DEFAULT 0,
    requested_by_id INTEGER NOT NULL CHECK (requested_by_id > 0),
    requested_by TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL,
    requested_at TEXT NOT NULL,
    image TEXT NOT NULL DEFAULT '',
    vcpu INTEGER NOT NULL DEFAULT 0,
    memory INTEGER NOT NULL DEFAULT 0,
    network TEXT NOT NULL DEFAULT '',
    golden_id TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    decided_at TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX golden_requests_open_idx ON golden_requests(repository_id)
    WHERE state IN ('requested', 'building')
-- +billet:end

-- +billet:statement
CREATE INDEX golden_requests_requester_idx ON golden_requests(requested_by_id, requested_at)
-- +billet:end
