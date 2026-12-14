-- migration 149: pool_join_token_release
--
-- A POOL HOST ENROLLS ONLY UNDER A TOKEN ITS ENROLLING PLANE'S OWN RELEASE MINTED (#1591).
--
-- join_tokens.minted_release is the billet build (version.Build) of the control plane
-- that minted a pool order's token, the release that plane rendered into the host's boot
-- and held the host's billet to (#1558). A host takes 10 to 40 minutes to prepare and its
-- token lives two hours, so the controller's release can change in between (a rollout's
-- rollback, a standby promoted mid-rollout, an upgrade or a downgrade by hand), and the
-- host would join a plane of another release with both of the host's own checks passing.
-- A plane spends a pool token only when this names its own build.
--
-- Empty for an operator's token, which names no release, and for every token minted
-- before this migration: only a plane from before it wrote one, so it was minted under
-- an older release than any plane that reads the column, and a pool's spend refuses it.

-- +billet:statement
ALTER TABLE join_tokens ADD COLUMN minted_release TEXT NOT NULL DEFAULT ''
-- +billet:end
