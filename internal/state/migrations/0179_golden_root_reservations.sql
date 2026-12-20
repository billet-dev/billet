-- migration 179: golden_root_reservations
--
-- A GOLDEN BUILD IS ADMITTED AGAINST server.workspaces.max_storage BEFORE ANYTHING OF IT IS WRITTEN, AND ITS
-- NODE REFUSES A ROOT PAST WHAT IT RESERVED (#516 stage 4c, ADR-017). Under the deployment's limit a build placed
-- on a node at wire 137 or newer reserves its root in the transaction that places it, admitted against the limit
-- beside every charge the limit already sums, and is charged that reservation from then on; its node holds the
-- clone to it (`root_held`), refusing before anything is cloned a root past it, or a store other than the one it
-- was placed in. A build placed on an older node, or with no limit set, reserves and holds nothing, and is
-- charged from its capture as before.
--
-- `reserved_bytes` is what the build reserved: the most of its requested root size (a runner golden's tier's
-- disk), the largest disk read of a golden of the same image in the same store, and the size a refusal last said
-- that image's root is there; nothing known reserves only the requested size, and the node's refusal says the
-- rest. A golden is charged the larger of its read disk and its reservation.
--
-- `refused_root_bytes` is the root size a build's node refused it for, on a golden failed so, which billet check
-- names with the command that asks for it again.
--
-- `golden_root_sizes` is what a node said, refusing a build, that an image's root is in a store: by the
-- generation the node resolved, never by the alias asked, with the image asked beside it for the next build of
-- it to reserve; recorded only from the answer of the process the build was handed to, while its registration
-- builds in that store at the wire.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK (reserved_bytes >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN root_held INTEGER NOT NULL DEFAULT 0 CHECK (root_held IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN refused_root_bytes INTEGER NOT NULL DEFAULT 0 CHECK (refused_root_bytes >= 0)
-- +billet:end

-- +billet:statement
CREATE TABLE golden_root_sizes (
	store_id    TEXT NOT NULL CHECK (store_id <> ''),
	generation  TEXT NOT NULL CHECK (generation <> ''),
	image       TEXT NOT NULL CHECK (image <> ''),
	bytes       INTEGER NOT NULL CHECK (bytes > 0),
	node        TEXT NOT NULL CHECK (node <> ''),
	recorded_at TEXT NOT NULL CHECK (recorded_at <> ''),
	PRIMARY KEY (store_id, generation)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX golden_root_sizes_image_idx ON golden_root_sizes(store_id, image)
-- +billet:end
