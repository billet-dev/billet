package state

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// edgeGitHubLinksVersion is the migration that indexes a person's sessions by
// their issuer and subject.
const edgeGitHubLinksVersion = 93

// A SESSION WHOSE SUBJECT OR ISSUER IS LONGER THAN 255 CHARACTERS IS GONE once the
// ledger moves to the migration that indexes them, so the indexes can be built
// (PostgreSQL bounds an index entry); every other session stays as it was.
func TestTheSubjectIndexesDropOnlyOverlongSubjects(t *testing.T) {
	t.Parallel()

	// THE FIXTURE IS WRITTEN JUST BEFORE THAT MIGRATION, never after: rewindNewest takes
	// back the newest (191, completion_by_lease), and this test takes back the rest (190, lease_runner_end, 189, runner_golden_hosts, 188, job_history_retention, 187, home_key_settled_by, 186, golden_passkeys, 185, keepalive_refusals, 184, idle_missed, 183,
	// job_github_started_at, 182,
	// workspace_root_discards, 181,
	// lease_proved_custody_hash, 180,
	// golden_root_reservations, 179, lease_scale_set,
	// 178, golden_family_owed, 177, kept_assignment_ends,
	// 176, golden_store_listings, 175, home_removal_guard,
	// 174, lease_launch, 173,
	// idle_stop, 172,
	// golden_disk_bytes, 171,
	// workspace_reservations_unchecked, 170,
	// workspace_volume_reserved, 169,
	// workspace_volume_bytes, 168, home_removal_events, 167, home_removal_target, 166, context_blob_attempt, 165,
	// golden_chrome, 164, keepalive_runs_application, 163,
	// browser_strict_egress, 162,
	// job_run_windows, 161, node_egress, 160, browser_session_context_runs, 159,
	// web_push, 158, job_guest_memory, 157, browser_session_egress, 156, pull_request_comments, 155,
	// job_scope_ids, 154 through 150, then 149, pool_join_token_release, 148,
	// schedule_credentials, 147, job_repository_ids,
	// 146, workspace_egress_closed,
	// 145, job_series_retention,
	// 144, golden_sizes,
	// 143, workspace_suspend_refusal,
	// 142, golden_disk, 141, workspace_start_waiting, 140,
	// golden_build_outputs, 139, node_cordon, 138,
	// workspace_recovered, 137,
	// node_guest_disks, 136,
	// schedule_attribution, 135,
	// workspace_suspend_holders, 134, node_guest_contract, 133, golden_requests, 132, golden_rebuilds, 131,
	// alert_outbox_reader_indexes, 130,
	// workspace_task_requests, 129, golden_barrier_revision, 128,
	// browser_allowed_hosts, 127,
	// node_guest_images, 126, schedule_run_publish, 125, application_audit, 124, browser_keepalive, 123, schedule_run_agent_restarts, 122,
	// workspace_home_persist_refusal, 121, application_events, 120, node_own_address, 119,
	// golden_components, 118,
	// workspace_schedules, 117,
	// workspace_shares, 116,
	// application_embed_origins, 115, golden_application, 114, golden_network, 113,
	// workspace_home_unsettled, 112, workspace_compute_homes, 111,
	// node_upgrade_claims, 110,
	// efs_home_probes, 109,
	// workspace_conversation, 108, kept_assignments, 107, workspace_forks, 106,
	// workspace_clone, 105,
	// browser_live_views, 104,
	// efs_homes, 103,
	// workspace_removal_guard, 102, browser_contexts, 101, browser_sessions, 100,
	// workspace_secrets_refusal, 99,
	// workspace_secret_sources, 98, applications, 97, workspace_token_refusal, 96,
	// workspace_destroy_proofs, 95, workspace_secrets, 94, workspace_suspends, and 93
	// itself), and must be taught any migration after those.
	if newestMigration != edgeGitHubLinksVersion+98 {
		t.Fatalf("the newest migration is %d, not %d which this test rewinds across; teach it the migrations "+
			"after", newestMigration, edgeGitHubLinksVersion+98)
	}

	dir := seededDir(t)
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rewindNewest(t, db)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range slices.Concat(undoLeaseRunnerEnd, undoRunnerGoldenHosts, undoJobHistoryRetention, undoHomeKeySettledBy, undoGoldenPasskeys, undoKeepAliveRefusals, undoIdleMissed, undoJobGitHubStartedAt, undoWorkspaceRootDiscards, undoLeaseProvedCustodyHash, undoGoldenRootReservations, undoLeaseScaleSet, undoGoldenFamilyOwed, undoKeptAssignmentEnds, undoGoldenStoreListings, undoHomeRemovalGuard, undoLeaseLaunch, undoIdleStop, undoGoldenDiskBytes, undoWorkspaceReservationsUnchecked, undoWorkspaceVolumeReserved, undoWorkspaceVolumeBytes, undoHomeRemovalEvents, undoHomeRemovalTarget, undoContextBlobAttempt, undoGoldenChrome, undoKeepAliveRunsApplication, undoBrowserStrictEgress, undoJobRunWindows, undoNodeEgress, undoBrowserSessionContextRuns, undoWebPush, undoJobGuestMemory, undoBrowserSessionEgress, undoPullRequestComments, undoJobScopeIDs, undoBrowserSessionHosts, undoHomeRemovals, undoWorkspaceConversations, undoScheduleMaxSuspended, undoScheduleRunStartCommit, undoPoolJoinTokenRelease, undoScheduleCredentials, undoJobRepositoryIDs, undoWorkspaceEgressClosed, undoJobSeriesRetention, undoGoldenSizes, undoWorkspaceSuspendRefusal, undoGoldenDisk, undoWorkspaceStartWaiting, undoGoldenBuildOutputs, undoNodeCordon, undoWorkspaceRecovered, undoNodeGuestDisks, undoScheduleAttribution, undoWorkspaceSuspendHolders, undoNodeGuestContract, undoGoldenRequests, undoGoldenRebuilds, undoAlertOutboxReaderIndexes, undoWorkspaceTaskRequests, undoGoldenBarrierRevision, undoBrowserAllowedHosts, undoNodeGuestImages, undoScheduleRunPublish, undoApplicationAudit, undoBrowserKeepAlive, undoScheduleRunAgentRestarts, undoWorkspaceHomePersistRefusal, undoApplicationEvents, undoNodeOwnAddress, undoGoldenComponents, undoWorkspaceSchedules, undoWorkspaceShares, undoApplicationEmbedOrigins, undoGoldenApplication, undoGoldenNetwork, undoWorkspaceHomeUnsettled, undoWorkspaceComputeHomes, undoNodeUpgradeClaims, undoEFSHomeProbes, undoWorkspaceConversation, undoKeptAssignments, undoWorkspaceForks, undoWorkspaceClone, undoBrowserLiveViews, undoEFSHomes, undoWorkspaceRemovalGuard, undoBrowserContexts, undoBrowserSessions, undoWorkspaceSecretsRefusal, undoWorkspaceSecretSources, undoApplications, undoWorkspaceTokenRefusal, undoWorkspaceDestroyProofs, undoWorkspaceSecrets, undoWorkspaceSuspends, undoEdgeGitHubLinks) {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version %d: %v", edgeGitHubLinksVersion-1, err)
	}

	for id, who := range map[string][2]string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": {"https://issuer.example", strings.Repeat("é", 255)},
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": {"https://issuer.example", strings.Repeat("s", 256)},
		"cccccccccccccccccccccccccccccccc": {"https://issuer.example/" + strings.Repeat("r", 233), "u-1"},
	} {
		issuer, subject := who[0], who[1]
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind,
				issuer, subject, created_at, expires_at) VALUES (?, ?, ?, 'oidc', ?, ?,
				'2026-12-01T09:00:00Z', '2026-12-01T21:00:00Z')`, id, id+id, id+id+"c", issuer, subject)

			return err
		}); err != nil {
			t.Fatalf("write the session of a %d-character subject: %v", len(subject), err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open the rewound ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var kept []int
	if err := db.View(t.Context(), func(tx Querier) error {
		rows, err := tx.QueryContext(t.Context(), `SELECT length(subject) FROM edge_sessions ORDER BY session_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				return err
			}
			kept = append(kept, n)
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("read the sessions: %v", err)
	}
	if len(kept) != 1 || kept[0] != 255 {
		t.Errorf("the sessions kept have subjects of %v characters; want the 255-character one alone, the "+
			"256-character subject and the 256-character issuer gone", kept)
	}
}
