-- migration 144: golden_sizes
--
-- A REPOSITORY'S GOLDEN SIZES (#519). A repository may declare, in its .billet/golden.yaml, the
-- sizes its golden is built in: each a name and a shape (vCPUs and memory), built as a golden of
-- its own, since a golden's memory is captured at its shape. The list is the control plane's alone,
-- kept out of the declaration's canonical encoding that a node and a guest are handed, and recorded
-- beside it by its own (goldenspec.Sizes.Encode), as a rebuild's opt-in is (migration 132).
--
-- sizes is the list the golden's declaration declared when it was built, '' for none, which every
-- golden recorded before this migration has. A create that names no size starts from the first one
-- its repository's newest golden declares, and a golden's own size is the declared one of its shape.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN sizes TEXT NOT NULL DEFAULT ''
-- +billet:end
