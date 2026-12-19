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
       rebuild, root_bytes, sizes, chrome, disk_bytes
  FROM goldens WHERE id = @id;

-- name: ListGoldens :many
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes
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
       rebuild, root_bytes, sizes, chrome, disk_bytes
  FROM goldens
 WHERE state = 'published'
 ORDER BY created_at, id;

-- name: ListUnsettledGoldens :many
-- Every golden the reconciler still has something to do for.
SELECT id, scope, image, vcpu, memory, provider, builder_compute, node, store_id, snapshot,
       deployment, disk, fingerprint, record_digest, state_digest, memory_digest, state, shared,
       requested_by, created_at, published_at, retired_at, removed_at, detail, repository_id, kind,
       network, application, application_commit, application_digest, components, barrier_revision,
       rebuild, root_bytes, sizes, chrome, disk_bytes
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
UPDATE goldens
   SET state = @to_state, published_at = @published_at, retired_at = @retired_at,
       removed_at = @removed_at, detail = @detail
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
