-- migration 171: workspace_reservations_unchecked
--
-- A RESERVATION NEVER HELD TO THE PROCESS HANDED ITS START IS FORGOTTEN (#516). Migration 170
-- reserved a workspace's checkout at the size its placed node said, and until this migration's
-- release nothing held that reservation to the process a start was then handed to, which could have
-- registered again at another size and created the checkout at that one. Storage admission trusts a
-- reservation where no size was read, so one already handed to a node and still unread is forgotten
-- here: it is a size the ledger cannot tell until a find of its VMM, or its next launch, reads the
-- checkout. One never handed to a node is kept, since the transaction that hands it over now holds it
-- to its process. A size read is never touched.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
UPDATE workspaces SET reserved_volume_bytes = 0
 WHERE volume_bytes = 0 AND reserved_volume_bytes > 0
   AND id IN (SELECT workspace_id FROM workspace_dispatches)
-- +billet:end
