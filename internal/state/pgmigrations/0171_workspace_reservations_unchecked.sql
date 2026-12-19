-- migration 171: workspace_reservations_unchecked
--
-- The twin of internal/state/migrations/0171_workspace_reservations_unchecked.sql; the reasoning is there.

-- +billet:statement
UPDATE workspaces SET reserved_volume_bytes = 0
 WHERE volume_bytes = 0 AND reserved_volume_bytes > 0
   AND id IN (SELECT workspace_id FROM workspace_dispatches);
-- +billet:end
