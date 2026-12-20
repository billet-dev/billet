-- Goldens: the ledger's record of each golden snapshot, the manifest every restore
-- carries back to the node (migration 86, #508, ADR-017).

-- name: InsertGolden :exec
INSERT INTO goldens
   (id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
    state, requested_by, created_at, repository_id, kind, network, application, application_commit,
    application_digest, rebuild, root_bytes, sizes)
VALUES (@id, @scope, @image, @vcpu, @memory, @provider, @builder_compute, @node, @store_id,
        @snapshot, 'building', @requested_by, @created_at, @repository_id, @kind, @network, @application,
        @application_commit, @application_digest, @rebuild, @root_bytes, @sizes);

-- name: ReadGolden :one
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       family_tried_at
  FROM goldens WHERE id = @id;

-- name: ListGoldens :many
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       family_tried_at
  FROM goldens
 WHERE (CAST(@include_removed AS BIGINT) = 1 OR state NOT IN ('removed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListPublishedGoldens :many
-- Every published golden, unbounded: the hosts' fingerprints are asked for each, and
-- no listing's bound may leave one out.
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       family_tried_at
  FROM goldens
 WHERE state = 'published'
 ORDER BY created_at, id;

-- name: ListUnsettledGoldens :many
-- Every golden the reconciler still has something to do for.
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       family_tried_at
  FROM goldens
 WHERE state IN ('building', 'publishing', 'retired', 'removing')
 ORDER BY created_at, id;

-- name: RecordGoldenRevision :execrows
-- The barrier revision a golden's forks prove, as a node said it (migration 129, #1321): only
-- over could-not-tell, so a revision once recorded is never changed by another answer.
UPDATE goldens
   SET barrier_revision = @barrier_revision
 WHERE id = @id AND barrier_revision = 0 AND CAST(@barrier_revision AS BIGINT) > 0;

-- name: RecordGoldenChrome :execrows
-- What a browser golden's builder said of Chrome's directory, as a node said it (migration 165,
-- #1109): only on a browser golden, only over not said, so a word once recorded is never changed.
UPDATE goldens
   SET chrome = @chrome
 WHERE id = @id AND kind = 'browser' AND chrome = '' AND CAST(@chrome AS TEXT) IN ('verified', 'unverified');

-- name: RecordGoldenEvidence :execrows
-- What the golden-build compute's node reported its capture published. Only while
-- the golden is building: evidence is written once, and never over a record a
-- restore may already have carried.
-- components is the generation's installed components as its node read them (#1230),
-- NULL for a node that could not tell, written with the evidence and never after.
UPDATE goldens
   SET deployment = @deployment, disk = @disk, fingerprint = @fingerprint,
       record_digest = @record_digest, state_digest = @state_digest,
       memory_digest = @memory_digest, components = @components, state = 'publishing'
 WHERE id = @id AND state = 'building';

-- name: SetGoldenState :execrows
-- Move a golden from exactly the state it was read in.
-- A golden that fails owes its family's reclaim a proof from then on (#516 stage 4b).
UPDATE goldens
   SET state = @to_state, published_at = @published_at, retired_at = @retired_at,
       removed_at = @removed_at, detail = @detail,
       family_owed = CASE WHEN @to_state = 'failed' THEN 1 ELSE family_owed END
 WHERE id = @id AND state = @from_state;

-- name: MarkGoldenShared :exec
-- A golden made fetchable through its store, after which any host of that store with
-- its fingerprint may restore it, not only one holding a copy.
UPDATE goldens SET shared = 1 WHERE id = @id;

-- name: UpsertGoldenCopy :exec
INSERT INTO golden_copies (golden_id, node, state, updated_at)
VALUES (@golden_id, @node, @state, @updated_at)
ON CONFLICT (golden_id, node) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at;

-- name: ListGoldenCopies :many
SELECT golden_id, node, state, updated_at FROM golden_copies
 WHERE golden_id = @golden_id
 ORDER BY node;

-- name: CountGoldenHolders :one
-- What still needs a golden: a workspace's or a browser session's compute restored
-- from it, or resumed from a generation of a workspace restored from it, that is still
-- charged; a workspace that names it and has not started; and a generation of such a
-- workspace that may still run (ADR-017: a suspension pins what it was taken on,
-- through a resume).
SELECT CAST((SELECT COUNT(*) FROM workspace_computes c
              WHERE c.golden_id = @golden_id AND c.kind IN ('workspace', 'browser_session')
                AND c.phase NOT IN ('gone', 'refused')) AS BIGINT) AS computes,
       CAST((SELECT COUNT(*) FROM workspaces w
              WHERE w.golden_id = @golden_id AND w.state = 'creating') AS BIGINT) AS creating,
       CAST((SELECT COUNT(*) FROM workspace_generations g
               JOIN workspaces w ON w.id = g.workspace_id
              WHERE w.golden_id = @golden_id AND w.state NOT IN ('destroyed', 'failed')
                AND g.state IN ('writing', 'complete', 'eligible', 'claimed')) AS BIGINT) AS generations;

-- name: ListGoldenBuilders :many
-- Every golden builder this deployment's ledger names, whatever became of it: the
-- builders of goldens a restore may still use or that removal has not finished, and
-- of golden-build computes still charged. A golden that failed before it was
-- published is no golden any restore can name, so its family is the sweep's once its
-- builder is gone. The reclaim sweep may remove a family only when its builder is
-- not here.
SELECT builder_compute AS builder FROM goldens WHERE state NOT IN ('removed', 'failed')
UNION
SELECT id AS builder FROM workspace_computes
 WHERE kind = 'golden_build' AND phase NOT IN ('gone', 'refused')
ORDER BY builder;

-- name: InsertGoldenBuildOutput :exec
-- Keep what a golden's unfit build said beside its failure: the first kept, so a retried
-- failure never replaces it.
INSERT INTO golden_build_outputs (golden_id, output, recorded_at)
VALUES (@golden_id, @output, @recorded_at)
ON CONFLICT (golden_id) DO NOTHING;

-- name: GetGoldenBuildOutput :many
-- What a golden's unfit build said, none for a golden that kept nothing.
SELECT output, recorded_at
  FROM golden_build_outputs
 WHERE golden_id = @golden_id;

-- name: RecordGoldenDiskBytes :execrows
-- The size a find read a golden's disk at (#516): the root of a VMM restored from it, or of the build
-- that made it, read from its device, which is the root ceiling of every workspace of the golden. An
-- observation, recorded only where it is more than what was read before: a golden's disk never
-- changes, so a smaller read is no truer, and never lowers every workspace of it's charge.
UPDATE goldens SET disk_bytes = @disk_bytes WHERE id = @id AND disk_bytes < @disk_bytes;

-- name: SumGoldenCharges :one
-- What every golden still holding its disk in a store is charged together (#516 stage 4): its disk's size
-- as a capture, a find or its store's listing read it, but only once a host at the wire that says what
-- goldens hold has listed its store (golden_store_listings); before that the store's goldens count nothing
-- (unenforced). A published, retired or removing golden holds its disk until its removal is recorded; one
-- still building or publishing, or failed while its builder is not proved gone or while it owes its family's
-- reclaim a proof (family_owed, #516 stage 4b), is charged only once its disk was read, never as a size the
-- ledger cannot tell (a build may never have cloned anything). A golden whose
-- disk is unread counts as a size the ledger cannot tell, which no sum may read as none, only once a
-- listing that should have read it could not (listing_unread); before that it too is unenforced. A
-- browser golden holds nothing in a store, and a golden on a store an operator acknowledged lost holds
-- nothing.
SELECT CAST(COALESCE(SUM(CASE WHEN EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                         THEN g.disk_bytes ELSE 0 END), 0) AS BIGINT) AS charged,
       CAST(COALESCE(SUM(CASE WHEN g.disk_bytes = 0 AND g.listing_unread = 1
                               AND EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                         THEN 1 ELSE 0 END), 0) AS BIGINT) AS unknown,
       CAST(COALESCE(SUM(CASE WHEN NOT EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                               OR (g.disk_bytes = 0 AND g.listing_unread = 0)
                         THEN 1 ELSE 0 END), 0) AS BIGINT) AS unenforced
  FROM goldens g
 WHERE g.kind <> 'browser'
   AND (g.state IN ('published', 'retired', 'removing')
        OR (g.disk_bytes > 0 AND (g.state IN ('building', 'publishing')
            OR (g.state = 'failed' AND (g.family_owed = 1 OR EXISTS (
                    SELECT 1 FROM workspace_computes c
                     WHERE c.id = g.builder_compute AND c.phase NOT IN ('gone', 'refused')))))))
   AND g.store_id NOT IN (SELECT l.store_id FROM lost_workspace_stores l WHERE l.ended_at = '');

-- name: ListGoldensOfUnknownCharge :many
-- The goldens SumGoldenCharges counts as charged a size the ledger cannot tell, oldest first, at most
-- max_rows: what a refusal and billet check name.
SELECT g.id, g.kind, g.state, g.scope, g.store_id
  FROM goldens g
 WHERE g.kind <> 'browser' AND g.disk_bytes = 0 AND g.listing_unread = 1
   AND g.state IN ('published', 'retired', 'removing')
   AND EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
   AND g.store_id NOT IN (SELECT l.store_id FROM lost_workspace_stores l WHERE l.ended_at = '')
 ORDER BY g.created_at, g.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListUnenforcedGoldenStores :many
-- Each store holding goldens SumGoldenCharges does not yet hold to the limit (#516 stage 4), with how many,
-- and whether a host at the wire that says what goldens hold has ever listed it: never (every golden of
-- it), or not since some of its unread goldens were published or retired. What billet check and billet
-- status say per store.
SELECT g.store_id,
       CAST(COUNT(*) AS BIGINT) AS goldens,
       CAST(CASE WHEN EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id) THEN 1 ELSE 0 END
           AS BIGINT) AS listed
  FROM goldens g
 WHERE g.kind <> 'browser'
   AND (g.state IN ('published', 'retired', 'removing')
        OR (g.disk_bytes > 0 AND (g.state IN ('building', 'publishing')
            OR (g.state = 'failed' AND (g.family_owed = 1 OR EXISTS (
                    SELECT 1 FROM workspace_computes c
                     WHERE c.id = g.builder_compute AND c.phase NOT IN ('gone', 'refused')))))))
   AND (NOT EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
        OR (g.disk_bytes = 0 AND g.listing_unread = 0))
   AND g.store_id NOT IN (SELECT l.store_id FROM lost_workspace_stores l WHERE l.ended_at = '')
 GROUP BY g.store_id
 ORDER BY g.store_id;

-- name: ListUnreadGoldensOfStore :many
-- The goldens of store_id a listing of it should read and whose disk is unread, not yet marked (#516 stage
-- 4): read before the listing is asked, so only a golden whose family was in the store then is held to
-- what its answer could not read.
SELECT g.id
  FROM goldens g
 WHERE g.store_id = @store_id AND g.kind <> 'browser' AND g.disk_bytes = 0 AND g.listing_unread = 0
   AND g.state IN ('published', 'retired', 'removing')
 ORDER BY g.id;

-- name: MarkGoldenListingUnread :execrows
-- That a listing of its store, which should have read golden id's disk, could not (#516 stage 4): only
-- while it is still unread and in a state whose family the store holds.
UPDATE goldens SET listing_unread = 1
 WHERE id = @id AND store_id = @store_id AND disk_bytes = 0 AND state IN ('published', 'retired', 'removing');

-- name: RecordGoldenDiskBytesByBuilder :execrows
-- The size a store said a golden family's disk is (#516 stage 4), named by its builder, in the store it
-- was built in, as RecordGoldenDiskBytes records a find's read: only where it is more than was read before.
UPDATE goldens SET disk_bytes = @disk_bytes
 WHERE builder_compute = @builder AND store_id = @store_id AND disk_bytes < @disk_bytes;

-- name: RecordGoldenStoreListing :exec
-- That a host at the wire that says what goldens hold listed store_id (#516 stage 4), in the transaction
-- that records the sizes it said: from then on the store's goldens are held to the limit. Which host and
-- when are an operator's to read; nothing orders by them.
INSERT INTO golden_store_listings (store_id, node, listed_at)
VALUES (@store_id, @node, @listed_at)
ON CONFLICT (store_id) DO UPDATE SET node = excluded.node, listed_at = excluded.listed_at;

-- name: ReadNodeGoldenStore :one
-- The store a node's current registration builds goldens in, that registration's epoch and wire (#516
-- stage 4): what a listing of a store, and a reclaim of a family from it, is held to before what it said
-- is recorded.
SELECT golden_store, epoch, wire_version, incarnation FROM nodes WHERE name = @name;

-- name: ListFailedBuildersOfStore :many
-- The builders of every failed golden of store_id (#516 stage 4b): a family a listing of the store reports
-- present that is one of these is a failed build's, which owes its reclaim a proof from then on.
SELECT builder_compute AS builder FROM goldens WHERE store_id = @store_id AND state = 'failed' ORDER BY builder_compute;

-- name: MarkFailedFamilyPresent :execrows
-- That a listing of store_id reported failed golden builder's family still present (#516 stage 4b): it owes
-- its reclaim a proof, which a golden that failed before migration 177 owed nothing of until now.
UPDATE goldens SET family_owed = 1
 WHERE builder_compute = @builder AND store_id = @store_id AND state = 'failed';

-- name: ListFailedGoldensOwingProof :many
-- The failed goldens whose family's reclaim is owed a proof and whose builder its own row proves gone (#516
-- stage 4b; a golden whose builder's row is missing stays charged), the least recently tried first, at most max_rows: what the golden pass asks a host of each one's
-- store to reclaim. A browser golden holds nothing in a store, and one on a store acknowledged lost holds
-- nothing either, so neither is asked.
SELECT g.id, g.builder_compute, g.store_id
  FROM goldens g
 WHERE g.state = 'failed' AND g.family_owed = 1 AND g.kind <> 'browser'
   AND EXISTS (SELECT 1 FROM workspace_computes c
                WHERE c.id = g.builder_compute AND c.kind = 'golden_build' AND c.phase IN ('gone', 'refused'))
   AND g.store_id NOT IN (SELECT l.store_id FROM lost_workspace_stores l WHERE l.ended_at = '')
 ORDER BY g.family_tried_at, g.created_at, g.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: MarkFailedFamilyTried :exec
-- That the golden pass asked every host of failed golden id's store for its family's proof at tried_at and none
-- gave it (#516 stage 4b): it is asked again after every other one owed has been.
UPDATE goldens SET family_tried_at = @tried_at WHERE id = @id AND state = 'failed';

-- name: SettleFailedFamily :execrows
-- That failed golden id's family's reclaim was proved (#516 stage 4b): it owes nothing from then on.
UPDATE goldens SET family_owed = 0 WHERE id = @id AND state = 'failed' AND family_owed = 1;
