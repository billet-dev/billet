-- Goldens: the ledger's record of each golden snapshot, the manifest every restore
-- carries back to the node (migration 86, #508, ADR-017).

-- name: InsertGolden :exec
INSERT INTO goldens
   (id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
    state, requested_by, created_at, repository_id, kind, network, application, application_commit,
    application_digest, rebuild, root_bytes, sizes, reserved_bytes, root_held)
VALUES (@id, @scope, @image, @vcpu, @memory, @provider, @builder_compute, @node, @store_id,
        @snapshot, 'building', @requested_by, @created_at, @repository_id, @kind, @network, @application,
        @application_commit, @application_digest, @rebuild, @root_bytes, @sizes, @reserved_bytes, @root_held);

-- name: ReadGolden :one
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       reserved_bytes, root_held, refused_root_bytes, refused_reason, passkeys, passkeys_product,
       passkeys_round
  FROM goldens WHERE id = @id;

-- name: ListGoldens :many
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes, listing_unread, family_owed,
       reserved_bytes, root_held, refused_root_bytes, refused_reason, passkeys, passkeys_product,
       passkeys_round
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
       reserved_bytes, root_held, refused_root_bytes, refused_reason, passkeys, passkeys_product,
       passkeys_round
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
       reserved_bytes, root_held, refused_root_bytes, refused_reason, passkeys, passkeys_product,
       passkeys_round
  FROM goldens
 WHERE state IN ('building', 'publishing', 'retired', 'removing')
 ORDER BY created_at, id;

-- name: RecordGoldenRevision :execrows
-- The barrier revision a golden's forks prove, as a node said it (migration 129, #1321): only
-- over could-not-tell, so a revision once recorded is never changed by another answer.
UPDATE goldens
   SET barrier_revision = @barrier_revision
 WHERE id = @id AND barrier_revision = 0 AND CAST(@barrier_revision AS BIGINT) > 0;

-- name: RecordGoldenPasskeys :execrows
-- Whether a browser golden's Chrome refuses passkeys, as its first session's engine answered (migration 186,
-- #2452), and which Chrome: only over could-not-tell, so a word once recorded is never changed by another start.
UPDATE goldens
   SET passkeys = @passkeys, passkeys_product = @product
 WHERE id = @id AND kind = 'browser' AND passkeys = '' AND passkeys_round = @round;

-- name: ForgetGoldenPasskeys :execrows
-- What a browser golden records of its passkeys goes, so its next session asks again, and no answer asked for before
-- is recorded (migration 186).
UPDATE goldens
   SET passkeys = '', passkeys_product = '', passkeys_round = passkeys_round + 1
 WHERE id = @id AND kind = 'browser' AND state = 'published';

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
-- A golden that fails owes a proof its family is gone from then on (#516 stage 4b); a browser golden holds
-- nothing in a store, and owes nothing.
UPDATE goldens
   SET state = @to_state, published_at = @published_at, retired_at = @retired_at,
       removed_at = @removed_at, detail = @detail,
       family_owed = CASE WHEN @to_state = 'failed' AND kind <> 'browser' THEN 1 ELSE family_owed END
 WHERE id = @id AND state = @from_state;

-- name: MarkGoldenShared :exec
-- A golden made fetchable through its store, after which any host of that store with
-- its fingerprint may restore it, not only one holding a copy.
UPDATE goldens SET shared = 1 WHERE id = @id;

-- name: UpsertGoldenCopy :exec
-- A copy recorded removed again keeps who said so (#2498): the controller may prove it a moment after an operator did.
INSERT INTO golden_copies (golden_id, node, state, updated_at)
VALUES (@golden_id, @node, @state, @updated_at)
ON CONFLICT (golden_id, node) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at,
  forgotten_by = CASE WHEN excluded.state = 'removed' THEN golden_copies.forgotten_by ELSE '' END,
  forgotten_reason = CASE WHEN excluded.state = 'removed' THEN golden_copies.forgotten_reason ELSE '' END;

-- name: ForgetGoldenCopy :execrows
-- An operator's word that a golden's copy on a host moved to another provider is gone (#2498).
UPDATE golden_copies
   SET state = 'removed', updated_at = @updated_at, forgotten_by = @forgotten_by,
       forgotten_reason = @forgotten_reason
 WHERE golden_id = @golden_id AND node = @node AND state <> 'removed';

-- name: ListGoldenCopies :many
SELECT golden_id, node, state, updated_at, forgotten_by, forgotten_reason FROM golden_copies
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
-- nothing. A golden whose build reserved its root (#516 stage 4c) is charged that reservation, whether its
-- store was listed or not: the larger of it and its disk until it is published, its disk once read after,
-- and its reservation while its disk is unread, which is the most its root was let hold.
SELECT CAST(COALESCE(SUM(CASE WHEN g.reserved_bytes > 0 OR EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                         THEN (CASE WHEN g.state IN ('building', 'publishing', 'failed') AND g.reserved_bytes > g.disk_bytes
                                    THEN g.reserved_bytes
                                    WHEN g.disk_bytes > 0 THEN g.disk_bytes
                                    ELSE g.reserved_bytes END)
                         ELSE 0 END), 0) AS BIGINT) AS charged,
       CAST(COALESCE(SUM(CASE WHEN g.disk_bytes = 0 AND g.reserved_bytes = 0 AND g.listing_unread = 1
                               AND EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                         THEN 1 ELSE 0 END), 0) AS BIGINT) AS unknown,
       CAST(COALESCE(SUM(CASE WHEN g.reserved_bytes = 0 AND (NOT EXISTS (SELECT 1 FROM golden_store_listings s WHERE s.store_id = g.store_id)
                               OR (g.disk_bytes = 0 AND g.listing_unread = 0))
                         THEN 1 ELSE 0 END), 0) AS BIGINT) AS unenforced
  FROM goldens g
 WHERE g.kind <> 'browser'
   AND (g.state IN ('published', 'retired', 'removing')
        OR ((g.disk_bytes > 0 OR g.reserved_bytes > 0) AND (g.state IN ('building', 'publishing')
            OR (g.state = 'failed' AND (g.family_owed = 1 OR EXISTS (
                    SELECT 1 FROM workspace_computes c
                     WHERE c.id = g.builder_compute AND c.phase NOT IN ('gone', 'refused')))))))
   AND g.store_id NOT IN (SELECT l.store_id FROM lost_workspace_stores l WHERE l.ended_at = '');

-- name: ListGoldensOfUnknownCharge :many
-- The goldens SumGoldenCharges counts as charged a size the ledger cannot tell, oldest first, at most
-- max_rows: what a refusal and billet check name.
SELECT g.id, g.kind, g.state, g.scope, g.store_id
  FROM goldens g
 WHERE g.kind <> 'browser' AND g.disk_bytes = 0 AND g.reserved_bytes = 0 AND g.listing_unread = 1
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
        OR ((g.disk_bytes > 0 OR g.reserved_bytes > 0) AND (g.state IN ('building', 'publishing')
            OR (g.state = 'failed' AND (g.family_owed = 1 OR EXISTS (
                    SELECT 1 FROM workspace_computes c
                     WHERE c.id = g.builder_compute AND c.phase NOT IN ('gone', 'refused')))))))
   AND g.reserved_bytes = 0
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

-- name: MarkFailedFamilyPresent :execrows
-- That a listing of store_id reported failed golden builder's family still present (#516 stage 4b): it owes
-- a proof that it is gone, which a golden that failed before migration 178 owed nothing of until now.
UPDATE goldens SET family_owed = 1
 WHERE builder_compute = @builder AND store_id = @store_id AND state = 'failed' AND kind <> 'browser';

-- name: ListFailedFamiliesOwingProof :many
-- The failed goldens of store_id whose family is owed a proof that it is gone and whose builder its own row
-- proves gone (#516 stage 4b; a golden whose builder's row is missing stays charged): read before a listing of
-- the store is asked, so nothing can have made their family since, and settled by that listing's absence of it.
SELECT g.id, g.builder_compute
  FROM goldens g
 WHERE g.store_id = @store_id AND g.state = 'failed' AND g.family_owed = 1 AND g.kind <> 'browser'
   AND EXISTS (SELECT 1 FROM workspace_computes c
                WHERE c.id = g.builder_compute AND c.golden_id = g.id AND c.kind = 'golden_build'
                  AND c.phase IN ('gone', 'refused'))
 ORDER BY g.id;

-- name: SettleFailedFamily :execrows
-- That a recorded listing of store_id, asked after failed golden id's builder was proved gone, does not hold
-- its family (#516 stage 4b): it owes nothing from then on.
UPDATE goldens SET family_owed = 0
 WHERE id = @id AND builder_compute = @builder AND store_id = @store_id AND state = 'failed' AND family_owed = 1;

-- name: ReadGoldenDiskFloor :one
-- The largest disk read of a golden of image in store_id (#516 stage 4c): the least a build of the same image
-- there reserves, since its root is a clone of the same generation or a later one.
SELECT CAST(COALESCE(MAX(disk_bytes), 0) AS BIGINT) AS bytes FROM goldens WHERE store_id = @store_id AND image = @image;

-- name: ReadGoldenRootSize :one
-- The largest size a node said, refusing a build, that image's root is in store_id (#516 stage 4c), by the
-- image asked or the generation it resolved to.
SELECT CAST(COALESCE(MAX(bytes), 0) AS BIGINT) AS bytes
  FROM golden_root_sizes
 WHERE store_id = @store_id AND (image = @image OR generation = @image);

-- name: RecordGoldenRootSize :exec
-- What a node said, refusing a build, that a generation's root is in store_id (#516 stage 4c), with the image
-- the build asked for, each pair kept: a generation's root never changes, so the larger said stands, with the
-- node that said it and when.
INSERT INTO golden_root_sizes (store_id, generation, image, bytes, node, recorded_at)
VALUES (@store_id, @generation, @image, @bytes, @node, @recorded_at)
ON CONFLICT (store_id, generation, image) DO UPDATE
   SET bytes = CASE WHEN excluded.bytes > golden_root_sizes.bytes THEN excluded.bytes ELSE golden_root_sizes.bytes END,
       node = CASE WHEN excluded.bytes > golden_root_sizes.bytes THEN excluded.node ELSE golden_root_sizes.node END,
       recorded_at = CASE WHEN excluded.bytes > golden_root_sizes.bytes THEN excluded.recorded_at
                          ELSE golden_root_sizes.recorded_at END;

-- name: FailGoldenForRoot :execrows
-- That golden id's build was refused by its node for its root, for reason, needing bytes where it said (#516
-- stage 4c): failed, owing no proof its family is gone, since its node proved nothing was started.
UPDATE goldens SET state = 'failed', detail = @detail, refused_reason = @reason, refused_root_bytes = @bytes,
       family_owed = 0
 WHERE id = @id AND state = 'building';

-- name: ListGoldensRefusedForRoot :many
-- The goldens failed because their node refused their build's root (#516 stage 4c) that no later build of the
-- same kind and shape, and the same repository by GitHub's id where it is one's, else the same scope, has
-- followed, oldest first, at most max_rows: what billet check names, with the command
-- that asks for each again.
SELECT g.id, g.kind, g.scope, g.repository_id, g.image, g.store_id, g.vcpu, g.memory, g.application, g.refused_reason,
       g.refused_root_bytes, g.reserved_bytes, g.detail
  FROM goldens g
 WHERE g.state = 'failed' AND g.refused_reason <> ''
   AND NOT EXISTS (SELECT 1 FROM goldens n WHERE n.kind = g.kind AND n.vcpu = g.vcpu
                      AND n.memory = g.memory AND n.created_at > g.created_at
                      AND (CASE WHEN g.repository_id > 0 THEN n.repository_id = g.repository_id
                                ELSE n.scope = g.scope END))
 ORDER BY g.created_at, g.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListUnheldGoldenNodes :many
-- The live nodes that build goldens in a store below the wire that holds a build's root to what it reserved
-- (#516 stage 4c), as their registration says: under server.workspaces.max_storage a build placed on one is
-- admitted against nothing and charged only once its disk is read, which billet check says per node.
SELECT name, wire_version FROM nodes
 WHERE live = 1 AND builds_goldens = 1 AND golden_store <> '' AND wire_version < CAST(@wire AS BIGINT)
 ORDER BY name;

-- name: FailPlacedGoldenBuild :execrows
-- That golden id's build failed while its builder was still placed, never handed to a node (#516 stage 4c):
-- failed with detail, owing no proof its family is gone, since nothing of it was started; one already failed
-- meanwhile (cancelled) keeps its own detail and owes nothing either.
UPDATE goldens
   SET state = 'failed',
       detail = CASE WHEN state = 'building' THEN @detail ELSE detail END,
       family_owed = 0
 WHERE id = @id AND state IN ('building', 'failed');

-- name: ClearFailedFamilyOwed :execrows
-- Failed golden id owes no proof its family is gone, its builder refused, proved to have started nothing
-- (#516 stage 4c).
UPDATE goldens SET family_owed = 0 WHERE id = @id AND state = 'failed';

-- name: NoteGoldenBuilding :execrows
-- What golden id waits for while its build is asked again (#2402), empty once it waits for nothing: only while it
-- is being built, so it never replaces why a golden failed.
UPDATE goldens SET detail = @detail WHERE id = @id AND state = 'building' AND detail <> @detail;
