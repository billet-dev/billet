package state

import (
	"context"
	"database/sql"
	"errors"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// THE GENERATED QUERIES ARE BOUND HERE, AND EVERY LEDGER-WRITING PACKAGE BINDS
// THEM THROUGH THIS FILE.
//
// sqlc owns exactly one thing: turning a named statement in
// internal/state/queries into a typed Go call. Everything this package exists
// for -- the process lock, the single writer, BEGIN IMMEDIATE, the busy retry,
// the durability pragmas, the maintenance fence and migrations -- stays here.
//
// ALL LEDGER SQL LIVES IN ONE QUERY DIRECTORY, including internal/alloc's and
// internal/rollout's, and that is what makes the guards worth having: the
// prepare-against-the-migrated-schema check, the read/write classification, the
// ASCII rule and the wildcard ban are written once and cover every domain. Those
// two packages therefore need a handle, so ReadQueries, WriteQueries, ReadOps
// and WriteOps are exported and depguard admits them as importers of
// internal/state/ledgerdb -- for its parameter and row types, never to construct
// a *Queries of their own. Nothing else may import it, because a *Queries in a
// caller's hands is the whole ledger with none of the above.
//
// WHY THE READ SIDE IS ADAPTED RATHER THAN WIDENED. sqlc's generated DBTX
// requires PrepareContext even with emit_prepared_queries: false -- measured, not
// assumed -- and Querier deliberately has two methods, because handing out
// anything wider would let a caller write through a connection that is supposed
// to be read-only. Widening Querier to satisfy DBTX would give that away for a
// code-generation convenience: a prepared INSERT is still an INSERT.
//
// So Querier is adapted instead. readOnlyDBTX forwards the two read methods and
// refuses the two write ones, which means a read handle cannot mutate even by
// accident, and the refusal is billet's own sentence rather than SQLite's
// "attempt to write a readonly database".
//
// AND THE SPLIT IS RESTORED AT COMPILE TIME by the two interfaces below. One
// generated *Queries carries every method, so binding it to the reader would
// have turned a compile-time separation into a runtime one; ReadQueries hands
// back ReadOps, which has no mutation on it at all.

// errReadOnlyHandle is what a mutating query gets when it reaches a handle that
// came from the query-only pool.
//
// A SENTINEL SO A TEST CAN ASSERT THE SEPARATION IS REAL, rather than asserting
// that "an error" came back -- which SQLite's own readonly refusal would also
// satisfy, from a different layer, for a different reason.
var errReadOnlyHandle = errors.New(
	"state: a mutating query was issued on a read-only handle; writes go through DB.Tx")

// ReadOps is every generated query that only reads.
//
// HAND-WRITTEN, AND THAT IS THE POINT: it is what ReadQueries returns, so an
// adapter bound to the query-only pool has no mutation in its method set. Adding
// a query means listing it in exactly one of these two interfaces, which
// TestEveryGeneratedQueryIsClaimedByExactlyOneHalf checks, and putting a
// mutation in the wrong one is caught by
// TestReadOpsHoldsExactlyTheQueriesThatOnlyRead rather than by review.
type ReadOps interface {
	AnyBarrierRunExists(ctx context.Context) (bool, error)
	ArrivalHasProof(ctx context.Context, node string) (bool, error)
	CertRevocation(ctx context.Context, serial string) (int64, error)
	CountActiveRunnerLeases(ctx context.Context, tier string) (int64, error)
	CountActiveRunnersAt(ctx context.Context, arg ledgerdb.CountActiveRunnersAtParams) (ledgerdb.CountActiveRunnersAtRow, error)
	CountCacheBlocks(ctx context.Context, arg ledgerdb.CountCacheBlocksParams) (int64, error)
	CountForceDestroyInState(ctx context.Context, state string) (int64, error)
	CountForceTargetsInState(ctx context.Context, arg ledgerdb.CountForceTargetsInStateParams) (int64, error)
	CountLiveWorkOnNode(ctx context.Context, arg ledgerdb.CountLiveWorkOnNodeParams) (int64, error)
	CountOpenInTier(ctx context.Context, tier string) (int64, error)
	CountOpenPerTier(ctx context.Context) ([]ledgerdb.CountOpenPerTierRow, error)
	CountOpenPerTierOnLiveHosts(ctx context.Context) ([]ledgerdb.CountOpenPerTierOnLiveHostsRow, error)
	CountOutstandingLeasesOnNode(ctx context.Context, node string) (int64, error)
	DisruptableLease(ctx context.Context, id string) ([]string, error)
	DisruptableLeasesOnNode(ctx context.Context, node string) ([]string, error)
	FleetClaimHolder(ctx context.Context, arg ledgerdb.FleetClaimHolderParams) (string, error)
	ForceDestroyInState(ctx context.Context, state string) (ledgerdb.ForceDestroy, error)
	ForceTargets(ctx context.Context, generation int64) ([]ledgerdb.ForceTargetsRow, error)
	HighestForceDestroyGeneration(ctx context.Context) (int64, error)
	HighestRolloutGeneration(ctx context.Context) (int64, error)
	HostReportsCompute(ctx context.Context, node string) (bool, error)
	LatestForceDestroy(ctx context.Context) (ledgerdb.ForceDestroy, error)
	ListAdmissionRows(ctx context.Context) ([]ledgerdb.Admission, error)
	ListAppliedMigrations(ctx context.Context) ([]ledgerdb.ListAppliedMigrationsRow, error)
	ListAttributedFailures(ctx context.Context, arg ledgerdb.ListAttributedFailuresParams) ([]ledgerdb.ListAttributedFailuresRow, error)
	ListRerunCandidates(ctx context.Context, arg ledgerdb.ListRerunCandidatesParams) ([]ledgerdb.ListRerunCandidatesRow, error)
	ListRerunDecisions(ctx context.Context, since string) ([]ledgerdb.ListRerunDecisionsRow, error)
	CountPendingCompletions(ctx context.Context) (int64, error)
	CountStrandedJobs(ctx context.Context, since string) ([]ledgerdb.CountStrandedJobsRow, error)
	CountStrandedRecoveries(ctx context.Context, since string) ([]ledgerdb.CountStrandedRecoveriesRow, error)
	ReadOpenRerun(ctx context.Context, arg ledgerdb.ReadOpenRerunParams) (ledgerdb.ReadOpenRerunRow, error)
	ListOpenReruns(ctx context.Context, arg ledgerdb.ListOpenRerunsParams) ([]ledgerdb.ListOpenRerunsRow, error)
	ListBoundRerunTiers(ctx context.Context, arg ledgerdb.ListBoundRerunTiersParams) ([]string, error)
	ListRerunCandidatesOfRun(ctx context.Context, arg ledgerdb.ListRerunCandidatesOfRunParams) ([]ledgerdb.ListRerunCandidatesOfRunRow, error)
	ListRerunTiers(ctx context.Context) ([]ledgerdb.RerunTier, error)
	ReadRerunOfAttempt(ctx context.Context, arg ledgerdb.ReadRerunOfAttemptParams) (ledgerdb.ReadRerunOfAttemptRow, error)
	CountRunReruns(ctx context.Context, arg ledgerdb.CountRunRerunsParams) (int64, error)
	ListRunningJobsForAlerts(ctx context.Context, arg ledgerdb.ListRunningJobsForAlertsParams) ([]ledgerdb.ListRunningJobsForAlertsRow, error)
	ListEndedJobsForAlerts(ctx context.Context, arg ledgerdb.ListEndedJobsForAlertsParams) ([]ledgerdb.ListEndedJobsForAlertsRow, error)
	ListStrandedJobsForAlerts(ctx context.Context,
		arg ledgerdb.ListStrandedJobsForAlertsParams) ([]ledgerdb.ListStrandedJobsForAlertsRow, error)
	ListAlertRules(ctx context.Context) ([]ledgerdb.AlertRule, error)
	ReadAlertRuleMute(ctx context.Context, name string) (string, error)
	ListAlertMarks(ctx context.Context, since string) ([]ledgerdb.ListAlertMarksRow, error)
	ReadAlertStreak(ctx context.Context, arg ledgerdb.ReadAlertStreakParams) (ledgerdb.ReadAlertStreakRow, error)
	ListAlertStreaks(ctx context.Context, maxRows int64) ([]ledgerdb.ListAlertStreaksRow, error)
	ListDueAlertNotices(ctx context.Context, arg ledgerdb.ListDueAlertNoticesParams) ([]ledgerdb.ListDueAlertNoticesRow, error)
	CountAlertNotices(ctx context.Context) ([]ledgerdb.CountAlertNoticesRow, error)
	ListFailedAlertNotices(ctx context.Context, maxRows int64) ([]ledgerdb.ListFailedAlertNoticesRow, error)
	ListAlertNoticesPage(ctx context.Context,
		arg ledgerdb.ListAlertNoticesPageParams) ([]ledgerdb.ListAlertNoticesPageRow, error)
	ListPendingAlertDestinations(ctx context.Context) ([]string, error)
	ListBarrierRuns(ctx context.Context, barrierID string) ([]ledgerdb.ListBarrierRunsRow, error)
	ListCacheBlocks(ctx context.Context) ([]ledgerdb.CacheBlock, error)
	ListCodeBuildRegistrationPaths(ctx context.Context, provider string) ([]ledgerdb.ListCodeBuildRegistrationPathsRow, error)
	ListContributingNodes(ctx context.Context) ([]ledgerdb.ListContributingNodesRow, error)
	ListCredentialSweeps(ctx context.Context) ([]ledgerdb.CredentialSweep, error)
	ListEnrollments(ctx context.Context) ([]ledgerdb.NodeEnrollment, error)
	ListEnrollmentsInState(ctx context.Context, state string) ([]ledgerdb.NodeEnrollment, error)
	ListExpiredLeases(ctx context.Context, arg ledgerdb.ListExpiredLeasesParams) ([]ledgerdb.ListExpiredLeasesRow, error)
	ListFleetClearance(ctx context.Context) ([]ledgerdb.ListFleetClearanceRow, error)
	ListForceDestroyCandidates(ctx context.Context, arg ledgerdb.ListForceDestroyCandidatesParams) ([]ledgerdb.ListForceDestroyCandidatesRow, error)
	ListHeldLeases(ctx context.Context, arg ledgerdb.ListHeldLeasesParams) ([]ledgerdb.ListHeldLeasesRow, error)
	ListHostsReportingCompute(ctx context.Context) ([]string, error)
	ListJobConclusionsForRequest(ctx context.Context, requestID sql.NullInt64) ([]sql.NullString, error)
	ListJobHistory(ctx context.Context, maxRows int64) ([]ledgerdb.ListJobHistoryRow, error)
	ListJoinTokenHashes(ctx context.Context) ([]string, error)
	ListJoinTokens(ctx context.Context) ([]ledgerdb.ListJoinTokensRow, error)
	ListKeptAssignments(ctx context.Context, arg ledgerdb.ListKeptAssignmentsParams) ([]ledgerdb.ListKeptAssignmentsRow, error)
	CountKeptCover(ctx context.Context, arg ledgerdb.CountKeptCoverParams) (ledgerdb.CountKeptCoverRow, error)
	ListLeaseIDsOnNode(ctx context.Context, arg ledgerdb.ListLeaseIDsOnNodeParams) ([]string, error)
	ListLiveNodeNames(ctx context.Context) ([]string, error)
	ListNodeInventories(ctx context.Context) ([]ledgerdb.ListNodeInventoriesRow, error)
	ListNodeCacheStores(ctx context.Context) ([]ledgerdb.ListNodeCacheStoresRow, error)
	ListNodeRegistrations(ctx context.Context) ([]ledgerdb.ListNodeRegistrationsRow, error)
	ReadNodeUpgradeClaim(ctx context.Context, name string) (ledgerdb.ReadNodeUpgradeClaimRow, error)
	ListNodeWireVersions(ctx context.Context) ([]ledgerdb.ListNodeWireVersionsRow, error)
	ListNodeGuestContracts(ctx context.Context) ([]ledgerdb.ListNodeGuestContractsRow, error)
	ListOutstandingLeases(ctx context.Context) ([]ledgerdb.ListOutstandingLeasesRow, error)
	ListOutstandingRemoteShapes(ctx context.Context) ([]ledgerdb.ListOutstandingRemoteShapesRow, error)
	ListOwedCompletions(ctx context.Context) ([]ledgerdb.PendingCompletion, error)
	ListPendingCompletions(ctx context.Context, tier string) ([]ledgerdb.PendingCompletion, error)
	ListPlaceableNodes(ctx context.Context) ([]ledgerdb.ListPlaceableNodesRow, error)
	ListPoolRunnersInTier(ctx context.Context, tier string) ([]ledgerdb.PoolRunner, error)
	ListQuarantinedLeaseIDsOn(ctx context.Context, arg ledgerdb.ListQuarantinedLeaseIDsOnParams) ([]string, error)
	ListFinishedStillHeld(ctx context.Context, now string) ([]ledgerdb.ListFinishedStillHeldRow, error)
	ListQuarantinedLeases(ctx context.Context, phase string) ([]ledgerdb.ListQuarantinedLeasesRow, error)
	ListRegisteredNodes(ctx context.Context) ([]ledgerdb.ListRegisteredNodesRow, error)
	ListRemoteCostNodes(ctx context.Context) ([]ledgerdb.ListRemoteCostNodesRow, error)
	ListRevokedCerts(ctx context.Context) ([]ledgerdb.RevokedCert, error)
	ListRolloutHistory(ctx context.Context, maxRows int64) ([]ledgerdb.Rollout, error)
	ReadNewestRolloutForTarget(ctx context.Context, targetDigest string) (ledgerdb.Rollout, error)
	ListRolloutNodeSteps(ctx context.Context, rolloutID string) ([]ledgerdb.ListRolloutNodeStepsRow, error)
	ListRolloutNodePhases(ctx context.Context, rolloutID string) ([]ledgerdb.ListRolloutNodePhasesRow, error)
	ListJobOutcomesByMinute(ctx context.Context, arg ledgerdb.ListJobOutcomesByMinuteParams) ([]ledgerdb.ListJobOutcomesByMinuteRow, error)
	ListRolloutNodes(ctx context.Context, rolloutID string) ([]ledgerdb.ListRolloutNodesRow, error)
	ListRunningLeasesWithReplacedHolder(ctx context.Context, arg ledgerdb.ListRunningLeasesWithReplacedHolderParams) ([]ledgerdb.ListRunningLeasesWithReplacedHolderRow, error)
	ListScaleSets(ctx context.Context, org string) ([]ledgerdb.ListScaleSetsRow, error)
	ListAllScaleSets(ctx context.Context) ([]ledgerdb.ListAllScaleSetsRow, error)
	ListNodeRenewedLeases(ctx context.Context, packed string) ([]ledgerdb.ListNodeRenewedLeasesRow, error)
	ListServiceableRunnerLeaseIDs(ctx context.Context, tier string) ([]string, error)
	ListTierReleases(ctx context.Context) ([]ledgerdb.TierRelease, error)
	LiveCertsFor(ctx context.Context, arg ledgerdb.LiveCertsForParams) ([]ledgerdb.IssuedCert, error)
	LiveJoinTokenExists(ctx context.Context, arg ledgerdb.LiveJoinTokenExistsParams) (bool, error)
	NodeRevocationCutoff(ctx context.Context, node string) (string, error)
	PendingCompletionOfLease(ctx context.Context, arg ledgerdb.PendingCompletionOfLeaseParams) (ledgerdb.PendingCompletion, error)
	PendingForceTargets(ctx context.Context, arg ledgerdb.PendingForceTargetsParams) ([]ledgerdb.PendingForceTargetsRow, error)
	ReadAdmission(ctx context.Context) (ledgerdb.ReadAdmissionRow, error)
	ReadBarrierRun(ctx context.Context, arg ledgerdb.ReadBarrierRunParams) (ledgerdb.ReadBarrierRunRow, error)
	ReadComputeBarrier(ctx context.Context) (ledgerdb.ReadComputeBarrierRow, error)
	ReadControllerClaim(ctx context.Context) (ledgerdb.ReadControllerClaimRow, error)
	ReadDeploymentBinding(ctx context.Context) (ledgerdb.ReadDeploymentBindingRow, error)
	ReadNodeHighestRelease(ctx context.Context, name string) (string, error)
	ReadReleaseWatermark(ctx context.Context) (ledgerdb.ReadReleaseWatermarkRow, error)
	ReadRetirement(ctx context.Context, deployment string) (ledgerdb.ControllerRetirement, error)
	ReadEnrollment(ctx context.Context, name string) (ledgerdb.NodeEnrollment, error)
	ReadEnrollmentFingerprint(ctx context.Context, name string) (string, error)
	ReadJoinTokenOrder(ctx context.Context, arg ledgerdb.ReadJoinTokenOrderParams) (ledgerdb.ReadJoinTokenOrderRow, error)
	ReadPoolOrder(ctx context.Context, orderID string) (ledgerdb.PoolOrder, error)
	CountPoolOrderAdmissions(ctx context.Context, arg ledgerdb.CountPoolOrderAdmissionsParams) (int64, error)
	ReadNodeReleaseFacts(ctx context.Context, name string) (ledgerdb.ReadNodeReleaseFactsRow, error)
	ListPoolClearanceTargets(ctx context.Context) ([]ledgerdb.ListPoolClearanceTargetsRow, error)
	ListPoolIdleHosts(ctx context.Context) ([]ledgerdb.ListPoolIdleHostsRow, error)
	ReadPoolIdleHost(ctx context.Context, orderID string) (ledgerdb.ReadPoolIdleHostRow, error)
	ListPoolServingHosts(ctx context.Context) ([]ledgerdb.ListPoolServingHostsRow, error)
	PoolHostReleased(ctx context.Context, name string) (bool, error)
	ReadNodeCustodyHash(ctx context.Context, name string) (string, error)
	ReadLeaseLaunch(ctx context.Context, id string) (ledgerdb.ReadLeaseLaunchRow, error)
	ListProvedLeases(ctx context.Context, node string) ([]ledgerdb.ListProvedLeasesRow, error)
	ReadProcessCustodyHash(ctx context.Context, arg ledgerdb.ReadProcessCustodyHashParams) ([]string, error)
	ListFencedUnrenewed(ctx context.Context, cutoff string) ([]ledgerdb.ListFencedUnrenewedRow, error)
	CountNodeHoldings(ctx context.Context, node string) (ledgerdb.CountNodeHoldingsRow, error)
	ReadNodeCordon(ctx context.Context, name string) (ledgerdb.ReadNodeCordonRow, error)
	ListCordonClearanceTargets(ctx context.Context) ([]ledgerdb.ListCordonClearanceTargetsRow, error)
	ListCordonedNodes(ctx context.Context) ([]ledgerdb.ListCordonedNodesRow, error)
	ListNodeOpenComputes(ctx context.Context, node string) ([]ledgerdb.ListNodeOpenComputesRow, error)
	ReadJobConclusion(ctx context.Context, leaseID string) (sql.NullString, error)
	ReadJobFailureReason(ctx context.Context, leaseID string) (string, error)
	ReadJobNode(ctx context.Context, leaseID string) (sql.NullString, error)
	ReadJobPlacement(ctx context.Context, leaseID string) (ledgerdb.ReadJobPlacementRow, error)
	ListCacheOutcomes(ctx context.Context, arg ledgerdb.ListCacheOutcomesParams) ([]ledgerdb.ListCacheOutcomesRow, error)
	ReadJobIdentity(ctx context.Context, jobID string) (int64, error)
	ReadJobIdentityByInternalID(ctx context.Context, internalID int64) (string, error)
	ReadJob(ctx context.Context, leaseID string) (ledgerdb.ReadJobRow, error)
	ReadJobWait(ctx context.Context, leaseID string) (ledgerdb.ReadJobWaitRow, error)
	ListJobWaits(ctx context.Context, arg ledgerdb.ListJobWaitsParams) ([]ledgerdb.ListJobWaitsRow, error)
	ListJobFacts(ctx context.Context, arg ledgerdb.ListJobFactsParams) ([]ledgerdb.ListJobFactsRow, error)
	ListJobFactsOfOwner(ctx context.Context, arg ledgerdb.ListJobFactsOfOwnerParams) ([]ledgerdb.ListJobFactsOfOwnerRow, error)
	ListJobFactsOfRepository(ctx context.Context, arg ledgerdb.ListJobFactsOfRepositoryParams) ([]ledgerdb.ListJobFactsOfRepositoryRow, error)
	ListJobFactsOfOwnerID(ctx context.Context, arg ledgerdb.ListJobFactsOfOwnerIDParams) ([]ledgerdb.ListJobFactsOfOwnerIDRow, error)
	ListJobFactsOfRepositoryID(ctx context.Context, arg ledgerdb.ListJobFactsOfRepositoryIDParams) ([]ledgerdb.ListJobFactsOfRepositoryIDRow, error)
	EarliestJobStart(ctx context.Context) (string, error)
	ListJobDetailPage(ctx context.Context,
		arg ledgerdb.ListJobDetailPageParams) ([]ledgerdb.ListJobDetailPageRow, error)
	ListPoolOrders(ctx context.Context) ([]ledgerdb.PoolOrder, error)
	ListJobRuntimes(ctx context.Context, arg ledgerdb.ListJobRuntimesParams) ([]ledgerdb.ListJobRuntimesRow, error)
	ListJobsForExport(ctx context.Context,
		arg ledgerdb.ListJobsForExportParams) ([]ledgerdb.ListJobsForExportRow, error)
	ListOpenLeasesForHold(ctx context.Context, maxRows int64) ([]ledgerdb.ListOpenLeasesForHoldRow, error)
	ListRetirableJobDetail(ctx context.Context, arg ledgerdb.ListRetirableJobDetailParams) ([]string, error)
	ListRetirableJobSeries(ctx context.Context, arg ledgerdb.ListRetirableJobSeriesParams) ([]string, error)
	CountTrimmableJobs(ctx context.Context,
		arg ledgerdb.CountTrimmableJobsParams) (ledgerdb.CountTrimmableJobsRow, error)
	CountAgedJobs(ctx context.Context, arg ledgerdb.CountAgedJobsParams) (ledgerdb.CountAgedJobsRow, error)
	ListTrimmableJobs(ctx context.Context, arg ledgerdb.ListTrimmableJobsParams) ([]string, error)
	ReadTrimmableBatch(ctx context.Context,
		arg ledgerdb.ReadTrimmableBatchParams) ([]ledgerdb.ReadTrimmableBatchRow, error)
	ReadJobHistoryTrim(ctx context.Context) (ledgerdb.ReadJobHistoryTrimRow, error)
	ReadUsageConfirmed(ctx context.Context) (ledgerdb.ReadUsageConfirmedRow, error)
	ListJobsAwaitingQueueTime(ctx context.Context,
		arg ledgerdb.ListJobsAwaitingQueueTimeParams) ([]ledgerdb.ListJobsAwaitingQueueTimeRow, error)
	ListJobsOfRun(ctx context.Context, arg ledgerdb.ListJobsOfRunParams) ([]string, error)
	ListJobSummaries(ctx context.Context,
		arg ledgerdb.ListJobSummariesParams) ([]ledgerdb.ListJobSummariesRow, error)
	ListPullRequestsDue(ctx context.Context,
		arg ledgerdb.ListPullRequestsDueParams) ([]ledgerdb.ListPullRequestsDueRow, error)
	CountPullRequestBodyRefusals(ctx context.Context, arg ledgerdb.CountPullRequestBodyRefusalsParams) (int64, error)
	ListPullRequestJobs(ctx context.Context,
		arg ledgerdb.ListPullRequestJobsParams) ([]ledgerdb.ListPullRequestJobsRow, error)
	ReadPullRequestComment(ctx context.Context,
		arg ledgerdb.ReadPullRequestCommentParams) ([]ledgerdb.ReadPullRequestCommentRow, error)
	ListJobsAwaitingRepositoryProof(ctx context.Context,
		arg ledgerdb.ListJobsAwaitingRepositoryProofParams) ([]ledgerdb.ListJobsAwaitingRepositoryProofRow, error)
	ListRunJobSummaries(ctx context.Context,
		arg ledgerdb.ListRunJobSummariesParams) ([]ledgerdb.ListRunJobSummariesRow, error)
	CountJobStates(ctx context.Context, arg ledgerdb.CountJobStatesParams) ([]ledgerdb.CountJobStatesRow, error)
	ListCountedJobsOfOwner(ctx context.Context, arg ledgerdb.ListCountedJobsOfOwnerParams) ([]ledgerdb.ListCountedJobsOfOwnerRow, error)
	ListCountedJobsOfRepository(ctx context.Context, arg ledgerdb.ListCountedJobsOfRepositoryParams) ([]ledgerdb.ListCountedJobsOfRepositoryRow, error)
	ListCountedJobsOfOwnerID(ctx context.Context, arg ledgerdb.ListCountedJobsOfOwnerIDParams) ([]ledgerdb.ListCountedJobsOfOwnerIDRow, error)
	ListCountedJobsOfRepositoryID(ctx context.Context, arg ledgerdb.ListCountedJobsOfRepositoryIDParams) ([]ledgerdb.ListCountedJobsOfRepositoryIDRow, error)
	ListLaunchMisses(ctx context.Context, arg ledgerdb.ListLaunchMissesParams) ([]ledgerdb.ListLaunchMissesRow, error)
	ListStrandedTiers(ctx context.Context) ([]ledgerdb.StrandedTier, error)
	ListStrandedToRecover(ctx context.Context,
		arg ledgerdb.ListStrandedToRecoverParams) ([]ledgerdb.ListStrandedToRecoverRow, error)
	CountOpenStrandedRecoveriesOfRun(ctx context.Context, arg ledgerdb.CountOpenStrandedRecoveriesOfRunParams) (int64, error)
	ListOpenStrandedRecoveries(ctx context.Context,
		arg ledgerdb.ListOpenStrandedRecoveriesParams) ([]ledgerdb.ListOpenStrandedRecoveriesRow, error)
	CountLaterLeasesOfJob(ctx context.Context,
		arg ledgerdb.CountLaterLeasesOfJobParams) (ledgerdb.CountLaterLeasesOfJobRow, error)
	ListUsageSince(ctx context.Context, arg ledgerdb.ListUsageSinceParams) ([]ledgerdb.ListUsageSinceRow, error)
	ReadUsageRecord(ctx context.Context, usageSeq int64) (ledgerdb.ReadUsageRecordRow, error)
	ListUnnumberedUsage(ctx context.Context, maxRows int64) ([]string, error)
	ReadAnyUnnumberedUsage(ctx context.Context) (bool, error)
	ReadJobUsage(ctx context.Context, leaseID string) (ledgerdb.JobUsage, error)
	ReadJobSeries(ctx context.Context, leaseID string) (ledgerdb.ReadJobSeriesRow, error)
	ReadJobDestinations(ctx context.Context, leaseID string) ([]ledgerdb.ReadJobDestinationsRow, error)
	ReadJobDestinationOpenings(ctx context.Context, leaseID string) (ledgerdb.ReadJobDestinationOpeningsRow, error)
	ReadJobGuestReport(ctx context.Context, leaseID string) (ledgerdb.JobGuestReport, error)
	ReadPushVAPIDKey(ctx context.Context) (ledgerdb.ReadPushVAPIDKeyRow, error)
	CountPushSubscriptions(ctx context.Context, ownerID int64) (int64, error)
	ReadPushSubscriptionByEndpoint(ctx context.Context,
		arg ledgerdb.ReadPushSubscriptionByEndpointParams) (string, error)
	ListPushSubscriptions(ctx context.Context, ownerID int64) ([]ledgerdb.ListPushSubscriptionsRow, error)
	ListLivePushSubscriptions(ctx context.Context,
		arg ledgerdb.ListLivePushSubscriptionsParams) ([]ledgerdb.ListLivePushSubscriptionsRow, error)
	PushSubscriptionStands(ctx context.Context,
		arg ledgerdb.PushSubscriptionStandsParams) (ledgerdb.PushSubscriptionStandsRow, error)
	ReadStandingPushSession(ctx context.Context,
		arg ledgerdb.ReadStandingPushSessionParams) (ledgerdb.ReadStandingPushSessionRow, error)
	ListStandingPushSessions(ctx context.Context,
		arg ledgerdb.ListStandingPushSessionsParams) ([]ledgerdb.ListStandingPushSessionsRow, error)
	ListPushWorkspaces(ctx context.Context,
		arg ledgerdb.ListPushWorkspacesParams) ([]ledgerdb.ListPushWorkspacesRow, error)
	ReadPushNotified(ctx context.Context, workspaceID string) (ledgerdb.PushNotified, error)
	ListJobGuestReportMemoryPage(ctx context.Context,
		arg ledgerdb.ListJobGuestReportMemoryPageParams) ([]ledgerdb.ListJobGuestReportMemoryPageRow, error)
	ListJobRunWindowPage(ctx context.Context,
		arg ledgerdb.ListJobRunWindowPageParams) ([]ledgerdb.ListJobRunWindowPageRow, error)
	ReadJobTestResults(ctx context.Context, leaseID string) (ledgerdb.JobTestResult, error)
	ReadLeaseRunnerEnd(ctx context.Context, id string) (ledgerdb.ReadLeaseRunnerEndRow, error)
	ReadLeaseHold(ctx context.Context, leaseID string) (ledgerdb.LeaseHold, error)
	ListHoldingLeaseHolds(ctx context.Context) ([]ledgerdb.LeaseHold, error)
	ListJobTestResults(ctx context.Context, arg ledgerdb.ListJobTestResultsParams) ([]ledgerdb.ListJobTestResultsRow, error)
	ListJobTestResultsPastRetention(ctx context.Context, arg ledgerdb.ListJobTestResultsPastRetentionParams) ([]string, error)
	ListJobTestResultsPastBound(ctx context.Context, arg ledgerdb.ListJobTestResultsPastBoundParams) ([]string, error)
	ReadJobEgress(ctx context.Context, leaseID string) (ledgerdb.JobEgress, error)
	ReadJobResult(ctx context.Context, leaseID string) (string, error)
	ReadJobStarted(ctx context.Context, leaseID string) (bool, error)
	ReadLease(ctx context.Context, id string) (ledgerdb.ReadLeaseRow, error)
	ReadLeaseCharge(ctx context.Context, id string) (ledgerdb.ReadLeaseChargeRow, error)
	ReadLeaseClosure(ctx context.Context, id string) (ledgerdb.ReadLeaseClosureRow, error)
	ReadLeaseEpoch(ctx context.Context, id string) (int64, error)
	ReadLeaseGitHubTarget(ctx context.Context, id string) (string, error)
	ReadLeaseScaleSet(ctx context.Context, id string) (int64, error)
	ReadLeaseRegistration(ctx context.Context, id string) (ledgerdb.ReadLeaseRegistrationRow, error)
	ReadLeaseJob(ctx context.Context, id string) (ledgerdb.ReadLeaseJobRow, error)
	ReadOtherOpenLeaseOfRequest(
		ctx context.Context, arg ledgerdb.ReadOtherOpenLeaseOfRequestParams,
	) (ledgerdb.ReadOtherOpenLeaseOfRequestRow, error)
	ListOpenLeasesOfRequest(
		ctx context.Context, requestID sql.NullInt64,
	) ([]ledgerdb.ListOpenLeasesOfRequestRow, error)
	ReadLeaseSettlement(ctx context.Context, id string) (ledgerdb.ReadLeaseSettlementRow, error)
	ReadLeaseTargetSize(ctx context.Context, id string) (ledgerdb.ReadLeaseTargetSizeRow, error)
	ReadListenerCapacity(ctx context.Context, tier string) (ledgerdb.ListenerCapacity, error)
	ReadNodeBarrierFence(ctx context.Context, name string) (ledgerdb.ReadNodeBarrierFenceRow, error)
	ReadNodeCapacity(ctx context.Context, name string) (ledgerdb.ReadNodeCapacityRow, error)
	ReadComputeNodeContact(ctx context.Context, id string) (ledgerdb.ReadComputeNodeContactRow, error)
	ReadNodeEpoch(ctx context.Context, name string) (int64, error)
	ReadNodeFence(ctx context.Context, name string) (ledgerdb.ReadNodeFenceRow, error)
	ReadNodeIncarnation(ctx context.Context, name string) (string, error)
	ReadNodeLiveness(ctx context.Context, name string) (int64, error)
	ReadNodeProvider(ctx context.Context, name string) (string, error)
	ReadNodeColdRunners(ctx context.Context, name string) (int64, error)
	ReadNodeRegistration(ctx context.Context, name string) (ledgerdb.ReadNodeRegistrationRow, error)
	ReadNodeSize(ctx context.Context, name string) (ledgerdb.ReadNodeSizeRow, error)
	ReadPoolRunnerByLease(ctx context.Context, leaseID string) (ledgerdb.PoolRunner, error)
	ReadPoolRunnerByName(ctx context.Context, runnerName string) (ledgerdb.PoolRunner, error)
	ReadPoolSlotIdentity(ctx context.Context, leaseID string) (int64, error)
	ReadRolloutControllerPhase(ctx context.Context, id string) (string, error)
	ReadRolloutInState(ctx context.Context, state string) (ledgerdb.Rollout, error)
	ReadEarliestBrowserKeepAlive(ctx context.Context) (ledgerdb.ReadEarliestBrowserKeepAliveRow, error)
	ReadEarliestOwedWebhookDelivery(ctx context.Context) (ledgerdb.ReadEarliestOwedWebhookDeliveryRow, error)
	ReadEarliestPendingAlertNotice(ctx context.Context) (ledgerdb.ReadEarliestPendingAlertNoticeRow, error)
	ReadNodeInventoryReport(ctx context.Context, node string) (ledgerdb.ReadNodeInventoryReportRow, error)
	ReadIdleStop(ctx context.Context) (ledgerdb.ReadIdleStopRow, error)
	ListIdleMissed(ctx context.Context, since string) ([]ledgerdb.IdleMissed, error)
	ReadIdleMissedReads(ctx context.Context) (ledgerdb.ReadIdleMissedReadsRow, error)
	ListWaitingKeepAliveSlots(ctx context.Context, arg ledgerdb.ListWaitingKeepAliveSlotsParams) ([]ledgerdb.ListWaitingKeepAliveSlotsRow, error)
	ListFiredKeepAliveSlots(ctx context.Context, arg ledgerdb.ListFiredKeepAliveSlotsParams) ([]ledgerdb.ListFiredKeepAliveSlotsRow, error)
	ListHeldKeepAliveSlotsFired(ctx context.Context, arg ledgerdb.ListHeldKeepAliveSlotsFiredParams) ([]ledgerdb.ListHeldKeepAliveSlotsFiredRow, error)
	ReadRolloutNodeProgress(ctx context.Context, arg ledgerdb.ReadRolloutNodeProgressParams) (ledgerdb.ReadRolloutNodeProgressRow, error)
	TotalUsage(ctx context.Context) (ledgerdb.TotalUsageRow, error)
	UsageByNode(ctx context.Context) ([]ledgerdb.UsageByNodeRow, error)
	ListGuardedCharges(ctx context.Context) ([]ledgerdb.ListGuardedChargesRow, error)
	UsageByNodeAndTier(ctx context.Context) ([]ledgerdb.UsageByNodeAndTierRow, error)
	ListFleetHosts(ctx context.Context) ([]ledgerdb.ListFleetHostsRow, error)
	UsageByTier(ctx context.Context) ([]ledgerdb.UsageByTierRow, error)
	UsageOnNode(ctx context.Context, node string) (ledgerdb.UsageOnNodeRow, error)
	ReadEdgeSession(ctx context.Context, tokenHash string) (ledgerdb.ReadEdgeSessionRow, error)
	ListEdgeSessions(ctx context.Context, arg ledgerdb.ListEdgeSessionsParams) ([]ledgerdb.ListEdgeSessionsRow, error)
	ListEdgeSessionsEndedSince(ctx context.Context,
		arg ledgerdb.ListEdgeSessionsEndedSinceParams) ([]ledgerdb.ListEdgeSessionsEndedSinceRow, error)
	ListEdgeSessionsWithPrefix(ctx context.Context, arg ledgerdb.ListEdgeSessionsWithPrefixParams) ([]string, error)
	ListStandingEdgeSessionIDs(ctx context.Context, arg ledgerdb.ListStandingEdgeSessionIDsParams) ([]string, error)
	// The GitHub accounts people an issuer signed in have linked (migration 93).
	ReadEdgeGitHubLink(ctx context.Context, arg ledgerdb.ReadEdgeGitHubLinkParams) (ledgerdb.ReadEdgeGitHubLinkRow, error)
	ReadEdgeGitHubLinkSubject(ctx context.Context, arg ledgerdb.ReadEdgeGitHubLinkSubjectParams) (string, error)
	ListEdgeGitHubLinks(ctx context.Context,
		arg ledgerdb.ListEdgeGitHubLinksParams) ([]ledgerdb.EdgeGithubLink, error)
	ReadStandingIssuerSession(ctx context.Context, arg ledgerdb.ReadStandingIssuerSessionParams) (string, error)
	CountStandingAssertionSessionsOf(ctx context.Context,
		arg ledgerdb.CountStandingAssertionSessionsOfParams) (int64, error)
	CountRecentAssertionSessionsOf(ctx context.Context,
		arg ledgerdb.CountRecentAssertionSessionsOfParams) (int64, error)
	// The edge's tokens (migration 92).
	ReadEdgeToken(ctx context.Context, tokenID string) (ledgerdb.ReadEdgeTokenRow, error)
	ReadEdgeTokensByID(ctx context.Context, packed string) ([]ledgerdb.ReadEdgeTokensByIDRow, error)
	ReadEdgeTokenByAccess(ctx context.Context, accessHash string) (ledgerdb.ReadEdgeTokenByAccessRow, error)
	ReadEdgeTokenByRefresh(ctx context.Context, refreshHash string) (ledgerdb.ReadEdgeTokenByRefreshRow, error)
	ReadRetiredEdgeToken(ctx context.Context, refreshHash string) (string, error)
	CountStandingEdgeTokensOf(ctx context.Context, arg ledgerdb.CountStandingEdgeTokensOfParams) (int64, error)
	CountRetiredEdgeTokensOf(ctx context.Context, tokenID string) (int64, error)
	EdgeSessionStands(ctx context.Context, arg ledgerdb.EdgeSessionStandsParams) (int64, error)
	// What a revocation pauses the schedules of, and whether a schedule's writer stands (#1421).
	ListEdgeSessionIDsOf(ctx context.Context, arg ledgerdb.ListEdgeSessionIDsOfParams) ([]string, error)
	EdgeCredentialSessionStands(ctx context.Context, arg ledgerdb.EdgeCredentialSessionStandsParams) (int64, error)
	ListEdgeTokenIDsOfSubject(ctx context.Context, subject string) ([]string, error)
	ListEdgeTokenIDsOfSubjectID(ctx context.Context, arg ledgerdb.ListEdgeTokenIDsOfSubjectIDParams) ([]string, error)
	EdgeCredentialTokenStands(ctx context.Context, arg ledgerdb.EdgeCredentialTokenStandsParams) (int64, error)
	ListEdgeTokens(ctx context.Context, arg ledgerdb.ListEdgeTokensParams) ([]ledgerdb.ListEdgeTokensRow, error)
	ListEdgeTokensEndedSince(ctx context.Context,
		arg ledgerdb.ListEdgeTokensEndedSinceParams) ([]ledgerdb.ListEdgeTokensEndedSinceRow, error)
	ListEdgeTokensWithPrefix(ctx context.Context, arg ledgerdb.ListEdgeTokensWithPrefixParams) ([]string, error)
	// Workspaces and goldens (migration 86).
	CountChargedComputesOfWorkspace(ctx context.Context, workspaceID string) (int64, error)
	CountGoldenHolders(ctx context.Context, goldenID string) (ledgerdb.CountGoldenHoldersRow, error)
	ListWorkspacesHoldingGenerationsOnNode(ctx context.Context, arg ledgerdb.ListWorkspacesHoldingGenerationsOnNodeParams) ([]string, error)
	CountOpenWorkspacesOfOwner(ctx context.Context, arg ledgerdb.CountOpenWorkspacesOfOwnerParams) (int64, error)
	ListGoldenBuilders(ctx context.Context) ([]string, error)
	ListGoldenCopies(ctx context.Context, goldenID string) ([]ledgerdb.GoldenCopy, error)
	ListGoldens(ctx context.Context, arg ledgerdb.ListGoldensParams) ([]ledgerdb.Golden, error)
	ListPublishedGoldens(ctx context.Context) ([]ledgerdb.Golden, error)
	ReadGoldenRebuild(ctx context.Context, repositoryID int64) (ledgerdb.GoldenRebuild, error)
	ListGoldenRebuilds(ctx context.Context) ([]ledgerdb.GoldenRebuild, error)
	CountBuildingGoldenRebuilds(ctx context.Context) (int64, error)
	ReadGoldenRequest(ctx context.Context, id string) (ledgerdb.GoldenRequest, error)
	ReadOpenGoldenRequest(ctx context.Context, repositoryID int64) ([]ledgerdb.GoldenRequest, error)
	ReadLatestGoldenRequest(ctx context.Context, repositoryID int64) ([]ledgerdb.GoldenRequest, error)
	ListGoldenRequests(ctx context.Context, arg ledgerdb.ListGoldenRequestsParams) ([]ledgerdb.GoldenRequest, error)
	ListGoldenRequestsOfRequester(ctx context.Context, arg ledgerdb.ListGoldenRequestsOfRequesterParams) (
		[]ledgerdb.GoldenRequest, error)
	CountGoldenRequestsOfRequesterSince(ctx context.Context, arg ledgerdb.CountGoldenRequestsOfRequesterSinceParams) (
		int64, error)
	CountGoldenRequestsOfRepositorySince(ctx context.Context,
		arg ledgerdb.CountGoldenRequestsOfRepositorySinceParams) (int64, error)
	ListIdleWorkspaces(ctx context.Context, cutoff string) ([]ledgerdb.ListIdleWorkspacesRow, error)
	ListNodeFingerprintsFor(ctx context.Context, image string) ([]ledgerdb.ListNodeFingerprintsForRow, error)
	ListOpenWorkspaceComputeIDsOn(ctx context.Context, node string) ([]ledgerdb.ListOpenWorkspaceComputeIDsOnRow, error)
	ListOpenWorkspaceComputes(ctx context.Context) ([]ledgerdb.WorkspaceCompute, error)
	ListOpenWorkspaceViews(ctx context.Context) ([]ledgerdb.WorkspaceView, error)
	ListOpenWorkspaces(ctx context.Context) ([]ledgerdb.Workspace, error)
	ListUnsettledGoldens(ctx context.Context) ([]ledgerdb.Golden, error)
	ListWorkspaceComputesOf(ctx context.Context, workspaceID string) ([]ledgerdb.WorkspaceCompute, error)
	ListWorkspaceGenerations(ctx context.Context, workspaceID string) ([]ledgerdb.WorkspaceGeneration, error)
	ListWorkspaceNodes(ctx context.Context) ([]ledgerdb.ListWorkspaceNodesRow, error)
	ListCordonedWorkspaceNodes(ctx context.Context) ([]ledgerdb.ListCordonedWorkspaceNodesRow, error)
	ListGuestHostsNotPlaceable(ctx context.Context) ([]ledgerdb.ListGuestHostsNotPlaceableRow, error)
	ListGoldenHolderHosts(ctx context.Context) ([]ledgerdb.ListGoldenHolderHostsRow, error)
	ListWorkspaces(ctx context.Context, arg ledgerdb.ListWorkspacesParams) ([]ledgerdb.Workspace, error)
	ListWorkspacesOfOwner(ctx context.Context, arg ledgerdb.ListWorkspacesOfOwnerParams) ([]ledgerdb.Workspace, error)
	ListWorkspacesOfConversation(ctx context.Context, arg ledgerdb.ListWorkspacesOfConversationParams) ([]ledgerdb.Workspace, error)
	ReadPastHolderOfConversation(ctx context.Context, arg ledgerdb.ReadPastHolderOfConversationParams) ([]ledgerdb.ReadPastHolderOfConversationRow, error)
	ReadPastWorkspaceConversation(ctx context.Context, arg ledgerdb.ReadPastWorkspaceConversationParams) ([]int64, error)
	ListOpenPastHoldersOfConversation(ctx context.Context, arg ledgerdb.ListOpenPastHoldersOfConversationParams) ([]ledgerdb.ListOpenPastHoldersOfConversationRow, error)
	ListOpenWorkspacesOfConversation(ctx context.Context, arg ledgerdb.ListOpenWorkspacesOfConversationParams) ([]ledgerdb.ListOpenWorkspacesOfConversationRow, error)
	ReadGolden(ctx context.Context, id string) (ledgerdb.Golden, error)
	GetGoldenBuildOutput(ctx context.Context, goldenID string) ([]ledgerdb.GetGoldenBuildOutputRow, error)
	ReadNodeDecommissionedAt(ctx context.Context, name string) (string, error)
	ReadNodeWorkspaceVolumeBytes(ctx context.Context, name string) (int64, error)
	SumWorkspaceCharges(ctx context.Context, arg ledgerdb.SumWorkspaceChargesParams) (ledgerdb.SumWorkspaceChargesRow, error)
	ListWorkspacesOfUnknownCharge(ctx context.Context, arg ledgerdb.ListWorkspacesOfUnknownChargeParams) ([]ledgerdb.ListWorkspacesOfUnknownChargeRow, error)
	ListUnsizedWorkspaceNodes(ctx context.Context) ([]string, error)
	SumGoldenCharges(ctx context.Context) (ledgerdb.SumGoldenChargesRow, error)
	ListGoldensOfUnknownCharge(ctx context.Context, maxRows int64) ([]ledgerdb.ListGoldensOfUnknownChargeRow, error)
	ListUnenforcedGoldenStores(ctx context.Context) ([]ledgerdb.ListUnenforcedGoldenStoresRow, error)
	ReadNodeGoldenStore(ctx context.Context, name string) (ledgerdb.ReadNodeGoldenStoreRow, error)
	ListUnreadGoldensOfStore(ctx context.Context, storeID string) ([]string, error)
	ListLostRoots(ctx context.Context) ([]ledgerdb.ListLostRootsRow, error)
	ListLostRootGenerations(ctx context.Context, computeID string) ([]string, error)
	ListFailedFamiliesOwingProof(ctx context.Context, storeID string) ([]ledgerdb.ListFailedFamiliesOwingProofRow, error)
	ReadGoldenDiskFloor(ctx context.Context, arg ledgerdb.ReadGoldenDiskFloorParams) (int64, error)
	ReadGoldenRootSize(ctx context.Context, arg ledgerdb.ReadGoldenRootSizeParams) (int64, error)
	ListGoldensRefusedForRoot(ctx context.Context, maxRows int64) ([]ledgerdb.ListGoldensRefusedForRootRow, error)
	ListUnheldGoldenNodes(ctx context.Context, wire int64) ([]ledgerdb.ListUnheldGoldenNodesRow, error)
	ReadWorkspace(ctx context.Context, id string) (ledgerdb.Workspace, error)
	ReadWorkspaceCompute(ctx context.Context, id string) (ledgerdb.WorkspaceCompute, error)
	ReadWorkspaceGeneration(ctx context.Context, id string) (ledgerdb.WorkspaceGeneration, error)
	ReadWorkspaceView(ctx context.Context, id string) (ledgerdb.WorkspaceView, error)
	// How a destroyed workspace's storage was settled (migration 96, #1085).
	ReadWorkspaceDispatch(ctx context.Context, workspaceID string) (ledgerdb.ReadWorkspaceDispatchRow, error)
	ReadWorkspaceDestroyProof(ctx context.Context, workspaceID string) (ledgerdb.ReadWorkspaceDestroyProofRow, error)
	ListWorkspaceComputeStores(ctx context.Context, workspaceID string) ([]string, error)
	ReadOpenLostWorkspaceStore(ctx context.Context, storeID string) (ledgerdb.ReadOpenLostWorkspaceStoreRow, error)
	CountStoreMembers(ctx context.Context, storeID string) (int64, error)
	ListStoreHosts(ctx context.Context, storeID string) ([]ledgerdb.ListStoreHostsRow, error)
	// EFS homes (migration 104, #1176).
	ReadEFSHomeOwner(ctx context.Context, arg ledgerdb.ReadEFSHomeOwnerParams) (int64, error)
	ListEFSHomeUIDsInRange(ctx context.Context, arg ledgerdb.ListEFSHomeUIDsInRangeParams) ([]int64, error)
	ReadEFSHomeUIDOwner(ctx context.Context, uid int64) (ledgerdb.ReadEFSHomeUIDOwnerRow, error)
	ReadEFSHomeAccessPoint(ctx context.Context,
		arg ledgerdb.ReadEFSHomeAccessPointParams) (ledgerdb.ReadEFSHomeAccessPointRow, error)
	CountEFSHomeAccessPointsOfOwner(ctx context.Context, arg ledgerdb.CountEFSHomeAccessPointsOfOwnerParams) (int64,
		error)
	// Workspace compute homes (migration 112, #1157, #1214).
	ListComputeHomes(ctx context.Context, computeID string) ([]ledgerdb.WorkspaceComputeHome, error)
	ListOwedClosedComputeHomes(ctx context.Context) ([]ledgerdb.WorkspaceComputeHome, error)
	ListOwedComputeHomes(ctx context.Context) ([]ledgerdb.ListOwedComputeHomesRow, error)
	ListSettledComputeHomes(ctx context.Context, maxRows int64) ([]ledgerdb.WorkspaceComputeHome, error)
	CountOwedComputeHomes(ctx context.Context) (int64, error)
	ListHomeOwners(ctx context.Context) ([]ledgerdb.ListHomeOwnersRow, error)
	// Home removals (migration 153, #1465).
	CountLiveWorkspacesOfHome(ctx context.Context, arg ledgerdb.CountLiveWorkspacesOfHomeParams) (int64, error)
	CountOwedComputeHomesOfOwner(ctx context.Context, arg ledgerdb.CountOwedComputeHomesOfOwnerParams) (int64, error)
	ReadOpenHomeRemoval(ctx context.Context, arg ledgerdb.ReadOpenHomeRemovalParams) (ledgerdb.HomeRemoval, error)
	ReadHomeRemoval(ctx context.Context, id string) (ledgerdb.HomeRemoval, error)
	ListOpenHomeRemovals(ctx context.Context, rowLimit int64) ([]ledgerdb.HomeRemoval, error)
	CountHomeEvidenceOfOwner(ctx context.Context, arg ledgerdb.CountHomeEvidenceOfOwnerParams) (int64, error)
	ListHomeRemovalEvents(ctx context.Context, rowLimit int64) ([]ledgerdb.HomeRemovalEvent, error)
	ListHomeRemovalEventsOfOwner(ctx context.Context, arg ledgerdb.ListHomeRemovalEventsOfOwnerParams) (
		[]ledgerdb.HomeRemovalEvent, error)
	ListHomeRemovalsOfOwner(ctx context.Context,
		arg ledgerdb.ListHomeRemovalsOfOwnerParams) ([]ledgerdb.HomeRemoval, error)
	CountRemovedHomeRemovalsOfTarget(ctx context.Context, arg ledgerdb.CountRemovedHomeRemovalsOfTargetParams) (int64,
		error)
	// Browser sessions' recorded hosts (migration 154, #1587).
	ReadApplicationHostRecording(ctx context.Context, applicationID string) ([]ledgerdb.ApplicationHostRecording, error)
	ReadBrowserSessionHostRecord(ctx context.Context, sessionID string) ([]ledgerdb.BrowserSessionHostRecord, error)
	ReadBrowserSessionEgress(ctx context.Context, sessionID string) ([]ledgerdb.BrowserSessionEgress, error)
	ListBrowserContextRuns(ctx context.Context, arg ledgerdb.ListBrowserContextRunsParams) ([]ledgerdb.ListBrowserContextRunsRow, error)
	ListNodesAtEgress(ctx context.Context, address string) ([]string, error)
	ReadBrowserSessionEgressByProbe(ctx context.Context,
		arg ledgerdb.ReadBrowserSessionEgressByProbeParams) ([]ledgerdb.BrowserSessionEgress, error)
	ListStrictBrowserContexts(ctx context.Context, applicationID string) ([]ledgerdb.ListStrictBrowserContextsRow, error)
	ListApplicationKeepAliveAnswers(ctx context.Context,
		arg ledgerdb.ListApplicationKeepAliveAnswersParams) ([]ledgerdb.ListApplicationKeepAliveAnswersRow, error)
	AwaitingBrowserSessionEgress(ctx context.Context, arg ledgerdb.AwaitingBrowserSessionEgressParams) ([]string, error)
	ListBrowserSessionHosts(ctx context.Context, sessionID string) ([]ledgerdb.BrowserSessionHost, error)
	ListBrowserSessionHostRecordsOf(ctx context.Context,
		arg ledgerdb.ListBrowserSessionHostRecordsOfParams) ([]ledgerdb.BrowserSessionHostRecord, error)
	ListRecordingSessionsOf(ctx context.Context, applicationID string) ([]string, error)
	// EFS home probes (migration 110, #1184).
	ListEFSHomeProbes(ctx context.Context) ([]ledgerdb.EfsHomeProbe, error)
	// Sealing (migration 90).
	CountDataKeysUnder(ctx context.Context, keyID string) (int64, error)
	CountDataKeysByKey(ctx context.Context) ([]ledgerdb.CountDataKeysByKeyRow, error)
	// Workspace secrets (migration 95, #1008).
	FindWorkspaceSecret(ctx context.Context, arg ledgerdb.FindWorkspaceSecretParams) (string, error)
	ListWorkspaceSecretEvents(ctx context.Context,
		arg ledgerdb.ListWorkspaceSecretEventsParams) ([]ledgerdb.WorkspaceSecretEvent, error)
	ListWorkspaceSecretRepositories(ctx context.Context,
		secretID string) ([]ledgerdb.ListWorkspaceSecretRepositoriesRow, error)
	ListWorkspaceSecrets(ctx context.Context,
		arg ledgerdb.ListWorkspaceSecretsParams) ([]ledgerdb.ListWorkspaceSecretsRow, error)
	ReadWorkspaceSecret(ctx context.Context, id string) (ledgerdb.ReadWorkspaceSecretRow, error)
	ReadWorkspaceSecretAndReach(ctx context.Context, id string) ([]ledgerdb.ReadWorkspaceSecretAndReachRow, error)
	// Workspace secrets' outside sources (migration 99, #1008).
	FindWorkspaceSecretSource(ctx context.Context, arg ledgerdb.FindWorkspaceSecretSourceParams) (string, error)
	ReadWorkspaceSecretSource(ctx context.Context, id string) (ledgerdb.WorkspaceSecretSource, error)
	ListWorkspaceSecretSources(ctx context.Context,
		arg ledgerdb.ListWorkspaceSecretSourcesParams) ([]ledgerdb.ListWorkspaceSecretSourcesRow, error)
	CountSourceDeclarations(ctx context.Context, sourceID string) (int64, error)
	ReadWorkspaceSecretSealed(ctx context.Context, id string) (ledgerdb.ReadWorkspaceSecretSealedRow, error)
	ListSourceDeclarations(ctx context.Context,
		arg ledgerdb.ListSourceDeclarationsParams) ([]ledgerdb.ListSourceDeclarationsRow, error)
	ResolveWorkspaceSecrets(ctx context.Context,
		arg ledgerdb.ResolveWorkspaceSecretsParams) ([]ledgerdb.ResolveWorkspaceSecretsRow, error)
	ReadSealedWorkspaceSecrets(ctx context.Context,
		arg ledgerdb.ReadSealedWorkspaceSecretsParams) ([]ledgerdb.ReadSealedWorkspaceSecretsRow, error)
	CurrentSealingKey(ctx context.Context) (ledgerdb.CurrentSealingKeyRow, error)
	ListSealingDataKeys(ctx context.Context) ([]ledgerdb.ListSealingDataKeysRow, error)
	ListSealingEvents(ctx context.Context, maxRows int64) ([]ledgerdb.SealingEvent, error)
	ListSealingKeys(ctx context.Context) ([]ledgerdb.SealingKey, error)
	ReadSealingDataKey(ctx context.Context, arg ledgerdb.ReadSealingDataKeyParams) (ledgerdb.ReadSealingDataKeyRow,
		error)
	// Applications and their keys (migration 98, #1025).
	ReadApplication(ctx context.Context, applicationID string) (ledgerdb.Application, error)
	ReadStandingApplicationNamed(ctx context.Context, name string) (ledgerdb.Application, error)
	ListApplications(ctx context.Context, arg ledgerdb.ListApplicationsParams) ([]ledgerdb.Application, error)
	CountApplicationsOwnedAs(ctx context.Context, ownerType string) (int64, error)
	ReadApplicationOwnerID(ctx context.Context, arg ledgerdb.ReadApplicationOwnerIDParams) (int64, error)
	// The embed origins of a browser session's standing application (migration 116, #1026).
	ReadBrowserSessionEmbedOrigins(ctx context.Context, sessionID string) ([]string, error)
	CountStandingApplicationKeys(ctx context.Context, arg ledgerdb.CountStandingApplicationKeysParams) (int64, error)
	ReadApplicationKey(ctx context.Context, keyID string) (ledgerdb.ReadApplicationKeyRow, error)
	ReadApplicationKeysByID(ctx context.Context, packed string) ([]ledgerdb.ReadApplicationKeysByIDRow, error)
	ReadApplicationKeyByHash(ctx context.Context, keyHash string) (ledgerdb.ReadApplicationKeyByHashRow, error)
	ListApplicationKeys(ctx context.Context,
		arg ledgerdb.ListApplicationKeysParams) ([]ledgerdb.ListApplicationKeysRow, error)
	ListStandingApplicationKeysNamed(ctx context.Context, prefix string) ([]string, error)
	ListApplicationKeysEndedSince(ctx context.Context,
		arg ledgerdb.ListApplicationKeysEndedSinceParams) ([]ledgerdb.ListApplicationKeysEndedSinceRow, error)
	ListApplicationEvents(ctx context.Context,
		arg ledgerdb.ListApplicationEventsParams) ([]ledgerdb.ApplicationEvent, error)
	ListApplicationAudit(ctx context.Context,
		arg ledgerdb.ListApplicationAuditParams) ([]ledgerdb.ApplicationEvent, error)
	ListApplicationAuditOf(ctx context.Context,
		arg ledgerdb.ListApplicationAuditOfParams) ([]ledgerdb.ApplicationEvent, error)
	ReadApplicationKeyPrefix(ctx context.Context, keyID string) (string, error)
	ApplicationKeyEventsSince(ctx context.Context, arg ledgerdb.ApplicationKeyEventsSinceParams) ([]string, error)
	// Applications' events and webhooks (migration 121, #1028).
	ListApplicationEventsAfter(ctx context.Context,
		arg ledgerdb.ListApplicationEventsAfterParams) ([]ledgerdb.ListApplicationEventsAfterRow, error)
	ReadApplicationWebhook(ctx context.Context, applicationID string) (ledgerdb.ApplicationWebhook, error)
	CountApplicationWebhooks(ctx context.Context, applicationID string) (int64, error)
	ListApplicationsWithDueDeliveries(ctx context.Context,
		arg ledgerdb.ListApplicationsWithDueDeliveriesParams) ([]string, error)
	ListDueApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.ListDueApplicationWebhookDeliveriesParams) ([]ledgerdb.ListDueApplicationWebhookDeliveriesRow, error)
	ReadApplicationWebhookDelivery(ctx context.Context, eventID string) (ledgerdb.ApplicationWebhookDelivery, error)
	WebhookDeliveryStillOwed(ctx context.Context, arg ledgerdb.WebhookDeliveryStillOwedParams) (int64, error)
	CountApplicationWebhookDeliveriesOf(ctx context.Context,
		applicationID string) ([]ledgerdb.CountApplicationWebhookDeliveriesOfRow, error)
	CountApplicationWebhookDeliveries(ctx context.Context) ([]ledgerdb.CountApplicationWebhookDeliveriesRow, error)
	ListFailedApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.ListFailedApplicationWebhookDeliveriesParams) ([]ledgerdb.ListFailedApplicationWebhookDeliveriesRow,
		error)
	// Browser sessions (migration 101, #1022).
	ReadBrowserSession(ctx context.Context, id string) (ledgerdb.BrowserSession, error)
	ReadBrowserSessionOfCompute(ctx context.Context, computeID string) (ledgerdb.BrowserSession, error)
	ListOpenBrowserSessions(ctx context.Context) ([]ledgerdb.BrowserSession, error)
	ListBrowserSessions(ctx context.Context, arg ledgerdb.ListBrowserSessionsParams) ([]ledgerdb.BrowserSession, error)
	ListBrowserSessionsOfApplication(ctx context.Context,
		arg ledgerdb.ListBrowserSessionsOfApplicationParams) ([]ledgerdb.BrowserSession, error)
	CountOpenBrowserSessionsOfApplication(ctx context.Context, applicationID string) (int64, error)
	ListBrowserSessionStartsSince(ctx context.Context, arg ledgerdb.ListBrowserSessionStartsSinceParams) ([]string,
		error)
	// Workspace schedules, their runs and a create's task (migration 115, #1321).
	ReadWorkspaceSchedule(ctx context.Context, id string) (ledgerdb.WorkspaceSchedule, error)
	ListWorkspaceSchedulesOfOwner(ctx context.Context,
		arg ledgerdb.ListWorkspaceSchedulesOfOwnerParams) ([]ledgerdb.WorkspaceSchedule, error)
	CountWorkspaceSchedulesOfOwner(ctx context.Context, ownerID int64) (int64, error)
	ListDueWorkspaceSchedules(ctx context.Context,
		arg ledgerdb.ListDueWorkspaceSchedulesParams) ([]ledgerdb.ListDueWorkspaceSchedulesRow, error)
	ReadWorkspaceScheduleRun(ctx context.Context, id string) (ledgerdb.WorkspaceScheduleRun, error)
	ListWorkspaceScheduleRuns(ctx context.Context,
		arg ledgerdb.ListWorkspaceScheduleRunsParams) ([]ledgerdb.WorkspaceScheduleRun, error)
	ListOpenWorkspaceScheduleRuns(ctx context.Context) ([]ledgerdb.WorkspaceScheduleRun, error)
	ListDueWorkspaceScheduleRemovals(ctx context.Context, now string) ([]ledgerdb.WorkspaceScheduleRun, error)
	ListAskedWorkspaceScheduleRemovals(ctx context.Context) ([]ledgerdb.WorkspaceScheduleRun, error)
	ListOpenWorkspaceScheduleSuspensions(ctx context.Context) ([]ledgerdb.WorkspaceScheduleRun, error)
	CountOpenRunsOfSchedule(ctx context.Context, scheduleID string) (int64, error)
	CountOpenAdmittedRunsOfOwner(ctx context.Context, ownerID int64) (int64, error)
	ReadScheduleRunStateOfCompute(ctx context.Context, arg ledgerdb.ReadScheduleRunStateOfComputeParams) (string,
		error)
	ListHeldWorkspacesOfSchedule(ctx context.Context, arg ledgerdb.ListHeldWorkspacesOfScheduleParams) ([]string,
		error)
	ListRunsNowOfOwner(ctx context.Context, arg ledgerdb.ListRunsNowOfOwnerParams) ([]string, error)
	ListAdmittedRunStartsOfOwner(ctx context.Context, arg ledgerdb.ListAdmittedRunStartsOfOwnerParams) ([]string,
		error)
	CountProvedHomesOfOwner(ctx context.Context, arg ledgerdb.CountProvedHomesOfOwnerParams) (int64, error)
	CountOpenWorkspacesNamed(ctx context.Context, arg ledgerdb.CountOpenWorkspacesNamedParams) (int64, error)
	ReadWorkspaceTask(ctx context.Context, workspaceID string) (ledgerdb.WorkspaceTask, error)
	ReadOpenWorkspaceTaskRequest(ctx context.Context, workspaceID string) (ledgerdb.WorkspaceTaskRequest, error)
	ReadWorkspaceTaskRequest(ctx context.Context, id string) (ledgerdb.WorkspaceTaskRequest, error)
	// Browser contexts (migration 102, #1023).
	ReadBrowserContext(ctx context.Context, id string) (ledgerdb.BrowserContext, error)
	ReadBrowserContextByExternalID(ctx context.Context,
		arg ledgerdb.ReadBrowserContextByExternalIDParams) (ledgerdb.BrowserContext, error)
	CountStandingBrowserContextsOfApplication(ctx context.Context, applicationID string) (int64, error)
	ListDeletedBrowserContexts(ctx context.Context, maxRows int64) ([]string, error)
	ListContextWriters(ctx context.Context, contextID string) ([]ledgerdb.ListContextWritersRow, error)
	ReadBrowserContextVersion(ctx context.Context, id string) (ledgerdb.BrowserContextVersion, error)
	ReadBrowserContextVersionOfSession(ctx context.Context, sessionID string) (ledgerdb.BrowserContextVersion,
		error)
	ReadNewestBrowserContextVersion(ctx context.Context, contextID string) (ledgerdb.BrowserContextVersion, error)
	ListBrowserContextBlobsToRemove(ctx context.Context,
		arg ledgerdb.ListBrowserContextBlobsToRemoveParams) ([]ledgerdb.ListBrowserContextBlobsToRemoveRow, error)
	CountBrowserContextBlobsFailing(ctx context.Context, store string) (int64, error)
	// Browser context keep-alive (migration 124, #1032).
	ReadBrowserKeepAlive(ctx context.Context, contextID string) (ledgerdb.BrowserKeepaliveSchedule, error)
	ListDueBrowserKeepAlives(ctx context.Context,
		arg ledgerdb.ListDueBrowserKeepAlivesParams) ([]ledgerdb.BrowserKeepaliveSchedule, error)
	ReadBrowserKeepAliveRun(ctx context.Context, id string) (ledgerdb.BrowserKeepaliveRun, error)
	CountBrowserKeepAliveRunsOfSlot(ctx context.Context, arg ledgerdb.CountBrowserKeepAliveRunsOfSlotParams) (int64, error)
	LatestBrowserKeepAliveRun(ctx context.Context, contextID string) (ledgerdb.BrowserKeepaliveRun, error)
	LatestBrowserKeepAliveSessionRun(ctx context.Context, contextID string) (string, error)
	CountBrowserKeepAliveStartsSince(ctx context.Context, since string) (int64, error)
	NthNewestBrowserKeepAliveStartSince(ctx context.Context, arg ledgerdb.NthNewestBrowserKeepAliveStartSinceParams) (string, error)
	EarliestBrowserKeepAliveAfter(ctx context.Context, after string) (ledgerdb.EarliestBrowserKeepAliveAfterRow, error)
	// Browser sessions' live views (migration 105, #1022).
	CountStandingBrowserLiveViews(ctx context.Context, arg ledgerdb.CountStandingBrowserLiveViewsParams) (int64, error)
	CountBrowserLiveViewsOfSession(ctx context.Context, sessionID string) (int64, error)
	ReadBrowserLiveViewByHash(ctx context.Context, tokenHash string) (ledgerdb.ReadBrowserLiveViewByHashRow, error)
	ReadBrowserLiveView(ctx context.Context, viewID string) (ledgerdb.ReadBrowserLiveViewRow, error)
	ReadBrowserLiveViewsByID(ctx context.Context, packed string) ([]ledgerdb.ReadBrowserLiveViewsByIDRow, error)
	ReadBrowserViewAdmission(ctx context.Context, viewID string) (ledgerdb.ReadBrowserViewAdmissionRow, error)
	ListBrowserLiveViewsRevokedSince(ctx context.Context,
		arg ledgerdb.ListBrowserLiveViewsRevokedSinceParams) ([]ledgerdb.ListBrowserLiveViewsRevokedSinceRow, error)
	// Workspace shares (migration 117, #1322).
	ListWorkspaceShares(ctx context.Context, workspaceID string) ([]ledgerdb.WorkspaceShare, error)
	ListSharesOfOpenWorkspaces(ctx context.Context) ([]ledgerdb.WorkspaceShare, error)
	ListWorkspacesSharedWith(ctx context.Context, arg ledgerdb.ListWorkspacesSharedWithParams) ([]ledgerdb.Workspace,
		error)
	ReadWorkspaceShare(ctx context.Context, arg ledgerdb.ReadWorkspaceShareParams) (ledgerdb.WorkspaceShare, error)
	CountWorkspaceShares(ctx context.Context, workspaceID string) (int64, error)
	ListWorkspaceShareEvents(ctx context.Context,
		arg ledgerdb.ListWorkspaceShareEventsParams) ([]ledgerdb.WorkspaceShareEvent, error)
	GitHubPersonKnown(ctx context.Context, arg ledgerdb.GitHubPersonKnownParams) (bool, error)
}

// WriteOps is ReadOps plus every generated query that mutates.
//
// It EMBEDS ReadOps because a write transaction reads too: a seal compares the
// admission generation it is about to overwrite, and a force-destroy reads the
// admission row it authorises against, both inside the transaction that writes.
type WriteOps interface {
	ReadOps

	AcknowledgePendingCompletion(ctx context.Context, arg ledgerdb.AcknowledgePendingCompletionParams) error
	AcknowledgePoolRunnerSource(ctx context.Context, arg ledgerdb.AcknowledgePoolRunnerSourceParams) error
	AdoptRetirement(ctx context.Context, arg ledgerdb.AdoptRetirementParams) (sql.Result, error)
	AdvanceRetirementToIntent(ctx context.Context, arg ledgerdb.AdvanceRetirementToIntentParams) (sql.Result, error)
	AdvanceRolloutController(ctx context.Context, arg ledgerdb.AdvanceRolloutControllerParams) error
	AdvanceRolloutNode(ctx context.Context, arg ledgerdb.AdvanceRolloutNodeParams) error
	ArchiveJobHistory(ctx context.Context, arg ledgerdb.ArchiveJobHistoryParams) error
	AssignLease(ctx context.Context, arg ledgerdb.AssignLeaseParams) error
	BindDeployment(ctx context.Context, arg ledgerdb.BindDeploymentParams) error
	BindLease(ctx context.Context, arg ledgerdb.BindLeaseParams) error
	BindPoolRunnerJob(ctx context.Context, arg ledgerdb.BindPoolRunnerJobParams) error
	BumpDispatchGeneration(ctx context.Context, name string) (int64, error)
	NextUsageSeq(ctx context.Context) (int64, error)
	TakeUsageSeqs(ctx context.Context, n int64) (int64, error)
	NumberUsage(ctx context.Context, arg ledgerdb.NumberUsageParams) (int64, error)
	BumpTierReleases(ctx context.Context, tier string) error
	ClaimController(ctx context.Context, arg ledgerdb.ClaimControllerParams) (int64, error)
	ClaimIdlePoolRunnerForRetirement(ctx context.Context, arg ledgerdb.ClaimIdlePoolRunnerForRetirementParams) (sql.Result, error)
	ClaimPoolRunnerForRetirement(ctx context.Context, arg ledgerdb.ClaimPoolRunnerForRetirementParams) (sql.Result, error)
	CompleteForceDestroy(ctx context.Context, arg ledgerdb.CompleteForceDestroyParams) error
	CompleteRetirement(ctx context.Context, arg ledgerdb.CompleteRetirementParams) (sql.Result, error)
	CorrectProvisionalHistory(ctx context.Context, arg ledgerdb.CorrectProvisionalHistoryParams) error
	CorrectProvisionalLease(ctx context.Context, arg ledgerdb.CorrectProvisionalLeaseParams) error
	DecideEnrollment(ctx context.Context, arg ledgerdb.DecideEnrollmentParams) error
	DecommissionNode(ctx context.Context, arg ledgerdb.DecommissionNodeParams) error
	DeleteBarrierRun(ctx context.Context, node string) error
	DeleteCacheBlock(ctx context.Context, arg ledgerdb.DeleteCacheBlockParams) error
	DeleteComputeBarrier(ctx context.Context) error
	DeleteEveryBarrierRun(ctx context.Context) error
	DeleteEveryNodeInventory(ctx context.Context) error
	DeleteMovedScaleSet(ctx context.Context, arg ledgerdb.DeleteMovedScaleSetParams) error
	DeletePoolRunner(ctx context.Context, leaseID string) error
	DeleteReservedRetirement(ctx context.Context, arg ledgerdb.DeleteReservedRetirementParams) (sql.Result, error)
	DeleteSettledCompletion(ctx context.Context, arg ledgerdb.DeleteSettledCompletionParams) error
	DeleteScaleSet(ctx context.Context, arg ledgerdb.DeleteScaleSetParams) error
	ExpireLease(ctx context.Context, arg ledgerdb.ExpireLeaseParams) error
	FenceQuarantinedLease(ctx context.Context, arg ledgerdb.FenceQuarantinedLeaseParams) error
	FinishRollout(ctx context.Context, arg ledgerdb.FinishRolloutParams) error
	ForgetEveryNode(ctx context.Context) error
	HeartbeatLease(ctx context.Context, arg ledgerdb.HeartbeatLeaseParams) error
	HeartbeatLeases(ctx context.Context, arg ledgerdb.HeartbeatLeasesParams) ([]ledgerdb.HeartbeatLeasesRow, error)
	HoldLease(ctx context.Context, arg ledgerdb.HoldLeaseParams) error
	InsertEnrollment(ctx context.Context, arg ledgerdb.InsertEnrollmentParams) error
	InsertForceDestroy(ctx context.Context, arg ledgerdb.InsertForceDestroyParams) error
	InsertForceDestroyTarget(ctx context.Context, arg ledgerdb.InsertForceDestroyTargetParams) error
	InsertJobIdentity(ctx context.Context, jobID string) error
	InsertJoinToken(ctx context.Context, arg ledgerdb.InsertJoinTokenParams) error
	InsertLease(ctx context.Context, arg ledgerdb.InsertLeaseParams) error
	InsertPoolRunner(ctx context.Context, arg ledgerdb.InsertPoolRunnerParams) error
	InsertPoolSlotIdentity(ctx context.Context, leaseID string) error
	InsertRetirement(ctx context.Context, arg ledgerdb.InsertRetirementParams) error
	InsertRollout(ctx context.Context, arg ledgerdb.InsertRolloutParams) error
	InsertRolloutNode(ctx context.Context, arg ledgerdb.InsertRolloutNodeParams) error
	MarkLeaseDeregistered(ctx context.Context, id string) error
	RecordLeaseRunnerEnd(ctx context.Context, arg ledgerdb.RecordLeaseRunnerEndParams) error
	MarkLeaseFailure(ctx context.Context, arg ledgerdb.MarkLeaseFailureParams) error
	MarkNodeDraining(ctx context.Context, arg ledgerdb.MarkNodeDrainingParams) (int64, error)
	CordonNode(ctx context.Context, arg ledgerdb.CordonNodeParams) (ledgerdb.CordonNodeRow, error)
	UncordonNode(ctx context.Context, arg ledgerdb.UncordonNodeParams) (int64, error)
	InsertIdleStop(ctx context.Context, arg ledgerdb.InsertIdleStopParams) error
	AdvanceIdleStop(ctx context.Context, arg ledgerdb.AdvanceIdleStopParams) (int64, error)
	DeleteIdleStop(ctx context.Context, beganAt string) (int64, error)
	InsertIdleMissed(ctx context.Context, arg ledgerdb.InsertIdleMissedParams) (int64, error)
	PruneIdleMissed(ctx context.Context, before string) error
	WriteIdleSlotsThrough(ctx context.Context, slotsThrough string) error
	HoldIdleSlots(ctx context.Context, room string) error
	WriteIdleQueueRead(ctx context.Context, at string) error
	WriteIdleQueueFailed(ctx context.Context, at string) error
	RecordCordonClearanceRun(ctx context.Context, arg ledgerdb.RecordCordonClearanceRunParams) (int64, error)
	EndCordonClearanceRun(ctx context.Context, name string) error
	MarkNodeNotLive(ctx context.Context, arg ledgerdb.MarkNodeNotLiveParams) error
	MarkPoolRunnerBusy(ctx context.Context, arg ledgerdb.MarkPoolRunnerBusyParams) error
	MarkPoolRunnerRetired(ctx context.Context, arg ledgerdb.MarkPoolRunnerRetiredParams) error
	FillPoolRunnerGitHubTarget(ctx context.Context, arg ledgerdb.FillPoolRunnerGitHubTargetParams) error
	MarkPoolRunnerRetiring(ctx context.Context, arg ledgerdb.MarkPoolRunnerRetiringParams) error
	ReclaimLease(ctx context.Context, arg ledgerdb.ReclaimLeaseParams) error
	RecordCredentialSweep(ctx context.Context, arg ledgerdb.RecordCredentialSweepParams) error
	RecordListenerCapacity(ctx context.Context, arg ledgerdb.RecordListenerCapacityParams) error
	InsertPoolOrder(ctx context.Context, arg ledgerdb.InsertPoolOrderParams) error
	MarkPoolOrderPlaced(ctx context.Context, arg ledgerdb.MarkPoolOrderPlacedParams) (int64, error)
	MarkPoolOrderUncertain(ctx context.Context, arg ledgerdb.MarkPoolOrderUncertainParams) (int64, error)
	MarkUncertainPoolOrderFound(ctx context.Context, arg ledgerdb.MarkUncertainPoolOrderFoundParams) (int64, error)
	RequestPoolOrderRelease(ctx context.Context, arg ledgerdb.RequestPoolOrderReleaseParams) (int64, error)
	ClosePoolOrder(ctx context.Context, arg ledgerdb.ClosePoolOrderParams) (int64, error)
	SealPoolOrder(ctx context.Context, arg ledgerdb.SealPoolOrderParams) (int64, error)
	MarkPoolOrderReleased(ctx context.Context, arg ledgerdb.MarkPoolOrderReleasedParams) (int64, error)
	MarkPoolOrderGone(ctx context.Context, arg ledgerdb.MarkPoolOrderGoneParams) (int64, error)
	MarkNodeDrainedForRelease(ctx context.Context, name string) error
	MarkPoolOrderRefused(ctx context.Context, arg ledgerdb.MarkPoolOrderRefusedParams) (int64, error)
	MarkPoolOrderAbandoned(ctx context.Context, arg ledgerdb.MarkPoolOrderAbandonedParams) (int64, error)
	LinkPoolOrderNode(ctx context.Context, arg ledgerdb.LinkPoolOrderNodeParams) (int64, error)
	HoldPoolOrderJoin(ctx context.Context, arg ledgerdb.HoldPoolOrderJoinParams) (int64, error)
	HoldLapsedPoolJoins(ctx context.Context, arg ledgerdb.HoldLapsedPoolJoinsParams) (int64, error)
	HoldLapsedPoolJoin(ctx context.Context, arg ledgerdb.HoldLapsedPoolJoinParams) (int64, error)
	ReleasePoolOrderJoin(ctx context.Context, arg ledgerdb.ReleasePoolOrderJoinParams) (int64, error)
	SpendPoolJoinToken(ctx context.Context, arg ledgerdb.SpendPoolJoinTokenParams) (sql.Result, error)
	RetirePoolJoinTokens(ctx context.Context, poolOrder string) error
	InsertAdmittedEnrollment(ctx context.Context, arg ledgerdb.InsertAdmittedEnrollmentParams) error
	AdmitPendingEnrollment(ctx context.Context, arg ledgerdb.AdmitPendingEnrollmentParams) (int64, error)
	RefreshLeaseHolder(ctx context.Context, arg ledgerdb.RefreshLeaseHolderParams) error
	RecordBarrierRun(ctx context.Context, arg ledgerdb.RecordBarrierRunParams) error
	RecordHistoryCacheObservation(ctx context.Context, arg ledgerdb.RecordHistoryCacheObservationParams) error
	RecordHistoryDisruption(ctx context.Context, arg ledgerdb.RecordHistoryDisruptionParams) error
	RecordIssuedCert(ctx context.Context, arg ledgerdb.RecordIssuedCertParams) error
	RecordJobAssignment(ctx context.Context, arg ledgerdb.RecordJobAssignmentParams) error
	RecordJobResult(ctx context.Context, arg ledgerdb.RecordJobResultParams) error
	RecordJobIdentity(ctx context.Context, arg ledgerdb.RecordJobIdentityParams) error
	RecordRepositoryProof(ctx context.Context, arg ledgerdb.RecordRepositoryProofParams) (int64, error)
	RecordRunPullRequestRead(ctx context.Context, arg ledgerdb.RecordRunPullRequestReadParams) error
	RecordRunPullRequests(ctx context.Context, arg ledgerdb.RecordRunPullRequestsParams) error
	ClearRunPullRequests(ctx context.Context, arg ledgerdb.ClearRunPullRequestsParams) error
	RecordPullRequestComment(ctx context.Context, arg ledgerdb.RecordPullRequestCommentParams) error
	RecordPullRequestCommentNext(ctx context.Context, arg ledgerdb.RecordPullRequestCommentNextParams) error
	MarkRunPullRequestCommentsStale(ctx context.Context, arg ledgerdb.MarkRunPullRequestCommentsStaleParams) error
	ClearPullRequestCommentCreateAsked(ctx context.Context,
		arg ledgerdb.ClearPullRequestCommentCreateAskedParams) error
	EnsurePullRequestComment(ctx context.Context, arg ledgerdb.EnsurePullRequestCommentParams) error
	ForgetPullRequestComment(ctx context.Context, arg ledgerdb.ForgetPullRequestCommentParams) error
	RecordPullRequestCommentFound(ctx context.Context, arg ledgerdb.RecordPullRequestCommentFoundParams) error
	RecordPullRequestCommentCreateAsked(ctx context.Context,
		arg ledgerdb.RecordPullRequestCommentCreateAskedParams) error
	RecordPullRequestBodyRefused(ctx context.Context, arg ledgerdb.RecordPullRequestBodyRefusedParams) error
	DecideStranded(ctx context.Context, arg ledgerdb.DecideStrandedParams) (int64, error)
	DecideJobStranded(ctx context.Context, arg ledgerdb.DecideJobStrandedParams) (int64, error)
	AskStrandedForTier(ctx context.Context, arg ledgerdb.AskStrandedForTierParams) error
	ForgetStrandedTier(ctx context.Context, tier string) error
	BeginStrandedRecovery(ctx context.Context, arg ledgerdb.BeginStrandedRecoveryParams) (int64, error)
	MoveStrandedRecovery(ctx context.Context, arg ledgerdb.MoveStrandedRecoveryParams) (int64, error)
	RefuseStrandedCancel(ctx context.Context, arg ledgerdb.RefuseStrandedCancelParams) (int64, error)
	SettleStrandedRecovery(ctx context.Context, arg ledgerdb.SettleStrandedRecoveryParams) (int64, error)
	RecordJobPhase(ctx context.Context, arg ledgerdb.RecordJobPhaseParams) error
	RecordJobRegistration(ctx context.Context, arg ledgerdb.RecordJobRegistrationParams) error
	InsertRerunIntent(ctx context.Context, arg ledgerdb.InsertRerunIntentParams) error
	AskRerunsForTier(ctx context.Context, arg ledgerdb.AskRerunsForTierParams) error
	ForgetRerunTier(ctx context.Context, tier string) error
	AddRerunTry(ctx context.Context, arg ledgerdb.AddRerunTryParams) error
	SettleRerun(ctx context.Context, arg ledgerdb.SettleRerunParams) error
	BindJobToRerun(ctx context.Context, arg ledgerdb.BindJobToRerunParams) error
	SettleJobsOfRerun(ctx context.Context, arg ledgerdb.SettleJobsOfRerunParams) error
	RecordJobRerunDecision(ctx context.Context, arg ledgerdb.RecordJobRerunDecisionParams) error
	InsertAlertRule(ctx context.Context, arg ledgerdb.InsertAlertRuleParams) error
	MuteAlertRule(ctx context.Context, arg ledgerdb.MuteAlertRuleParams) error
	UnmuteAlertRule(ctx context.Context, name string) (int64, error)
	InsertAlertMark(ctx context.Context, arg ledgerdb.InsertAlertMarkParams) (int64, error)
	WriteAlertStreak(ctx context.Context, arg ledgerdb.WriteAlertStreakParams) error
	InsertAlertNotice(ctx context.Context, arg ledgerdb.InsertAlertNoticeParams) error
	RetryAlertNotice(ctx context.Context, arg ledgerdb.RetryAlertNoticeParams) error
	SettleAlertNotice(ctx context.Context, arg ledgerdb.SettleAlertNoticeParams) error
	PruneAlertMarks(ctx context.Context, before string) error
	PruneAlertNotices(ctx context.Context, before string) error
	PruneAlertStreaks(ctx context.Context, arg ledgerdb.PruneAlertStreaksParams) error
	FailPendingAlertNotices(ctx context.Context, arg ledgerdb.FailPendingAlertNoticesParams) (int64, error)
	RecordJobRunnerID(ctx context.Context, arg ledgerdb.RecordJobRunnerIDParams) error
	RecordJobUsage(ctx context.Context, arg ledgerdb.RecordJobUsageParams) (int64, error)
	RecordJobSeries(ctx context.Context, arg ledgerdb.RecordJobSeriesParams) error
	RecordJobDestinations(ctx context.Context, arg ledgerdb.RecordJobDestinationsParams) error
	KeepAssignments(ctx context.Context, arg ledgerdb.KeepAssignmentsParams) ([]string, error)
	PruneKeptAssignmentEnds(ctx context.Context, cutoff string) (int64, error)
	EndKeptAssignments(ctx context.Context, arg ledgerdb.EndKeptAssignmentsParams) (int64, error)
	ForgetKeptAssignments(ctx context.Context, arg ledgerdb.ForgetKeptAssignmentsParams) ([]string, error)
	RecordJobDestinationOpenings(ctx context.Context, arg ledgerdb.RecordJobDestinationOpeningsParams) error
	RecordJobGuestReport(ctx context.Context, arg ledgerdb.RecordJobGuestReportParams) (int64, error)
	RecordPushVAPIDKey(ctx context.Context, arg ledgerdb.RecordPushVAPIDKeyParams) (int64, error)
	InsertPushSubscription(ctx context.Context, arg ledgerdb.InsertPushSubscriptionParams) error
	ReplacePushSubscription(ctx context.Context, arg ledgerdb.ReplacePushSubscriptionParams) (int64, error)
	DeletePushSubscription(ctx context.Context, arg ledgerdb.DeletePushSubscriptionParams) (int64, error)
	ForgetPushSubscription(ctx context.Context, arg ledgerdb.ForgetPushSubscriptionParams) (int64, error)
	DeletePushSubscriptionsOfSession(ctx context.Context, sessionID string) (int64, error)
	DeletePushSubscriptionsOfEndedSessions(ctx context.Context) (int64, error)
	DeleteStalePushSubscriptions(ctx context.Context, now string) (int64, error)
	RecordPushNotified(ctx context.Context, arg ledgerdb.RecordPushNotifiedParams) (int64, error)
	DeleteStalePushNotified(ctx context.Context, now string) (int64, error)
	ResetPushNotifiedOfOwner(ctx context.Context, ownerID int64) (int64, error)
	DeleteOtherOwnersPushSubscription(ctx context.Context,
		arg ledgerdb.DeleteOtherOwnersPushSubscriptionParams) (int64, error)
	RecordJobGuestMemories(ctx context.Context, arg ledgerdb.RecordJobGuestMemoriesParams) (int64, error)
	RecordJobRunWindows(ctx context.Context, arg ledgerdb.RecordJobRunWindowsParams) (int64, error)
	RecordJobTestResults(ctx context.Context, arg ledgerdb.RecordJobTestResultsParams) (int64, error)
	DeleteJobTestResults(ctx context.Context, packed string) (int64, error)
	RecordJobEgress(ctx context.Context, arg ledgerdb.RecordJobEgressParams) (int64, error)
	OpenLeaseHold(ctx context.Context, arg ledgerdb.OpenLeaseHoldParams) error
	EndLeaseHold(ctx context.Context, arg ledgerdb.EndLeaseHoldParams) (int64, error)
	EndHoldingLeaseHolds(ctx context.Context, arg ledgerdb.EndHoldingLeaseHoldsParams) (int64, error)
	DeleteEndedLeaseHolds(ctx context.Context, before string) (int64, error)
	MarkJobDetailRetired(ctx context.Context, arg ledgerdb.MarkJobDetailRetiredParams) (int64, error)
	MarkJobSeriesRetired(ctx context.Context, arg ledgerdb.MarkJobSeriesRetiredParams) (int64, error)
	TrimJobUsage(ctx context.Context, packed string) error
	TrimJobSeries(ctx context.Context, packed string) error
	TrimJobRunWindows(ctx context.Context, packed string) error
	TrimJobDestinations(ctx context.Context, packed string) error
	TrimJobDestinationOpenings(ctx context.Context, packed string) error
	TrimJobGuestReports(ctx context.Context, packed string) error
	TrimJobGuestMemory(ctx context.Context, packed string) error
	TrimJobEgress(ctx context.Context, packed string) error
	TrimJobTestResults(ctx context.Context, packed string) error
	TrimLeaseRunnerEnds(ctx context.Context, packed string) error
	TrimJobHistory(ctx context.Context, packed string) (int64, error)
	TrimLeases(ctx context.Context, packed string) (int64, error)
	TrimJobIdentities(ctx context.Context, arg ledgerdb.TrimJobIdentitiesParams) (int64, error)
	TrimPoolSlotIdentities(ctx context.Context, arg ledgerdb.TrimPoolSlotIdentitiesParams) (int64, error)
	TrimStrandedRecoveries(ctx context.Context, arg ledgerdb.TrimStrandedRecoveriesParams) (int64, error)
	TrimJobReruns(ctx context.Context, arg ledgerdb.TrimJobRerunsParams) (int64, error)
	TrimRunPullRequests(ctx context.Context, arg ledgerdb.TrimRunPullRequestsParams) error
	TrimRunPullRequestReads(ctx context.Context, arg ledgerdb.TrimRunPullRequestReadsParams) (int64, error)
	RecordJobHistoryTrim(ctx context.Context, arg ledgerdb.RecordJobHistoryTrimParams) error
	RecordUsageConfirmed(ctx context.Context, arg ledgerdb.RecordUsageConfirmedParams) error
	DeleteRetiredJobSeries(ctx context.Context, stamp string) (int64, error)
	DeleteRetiredJobRunWindows(ctx context.Context, stamp string) (int64, error)
	DeleteRetiredJobDestinations(ctx context.Context, stamp string) (int64, error)
	DeleteRetiredJobDestinationOpenings(ctx context.Context, stamp string) (int64, error)
	ForgetRetiredJobDestinationTotals(ctx context.Context, stamp string) error
	DeleteRetiredJobGuestReports(ctx context.Context, stamp string) (int64, error)
	DeleteRetiredJobGuestMemory(ctx context.Context, stamp string) (int64, error)
	DeleteRetiredJobEgress(ctx context.Context, stamp string) (int64, error)
	RecordJobRun(ctx context.Context, arg ledgerdb.RecordJobRunParams) error
	RecordJobStart(ctx context.Context, arg ledgerdb.RecordJobStartParams) error
	BackfillFailureReason(ctx context.Context, arg ledgerdb.BackfillFailureReasonParams) error
	ConcludeWithdrawnLaunch(ctx context.Context, leaseID string) error
	BackfillLeaseFailureReason(ctx context.Context, arg ledgerdb.BackfillLeaseFailureReasonParams) error
	RecordLeaseCacheObservation(ctx context.Context, arg ledgerdb.RecordLeaseCacheObservationParams) error
	RecordLeaseDisruption(ctx context.Context, arg ledgerdb.RecordLeaseDisruptionParams) error
	RecordLeaseGitHubTarget(ctx context.Context, arg ledgerdb.RecordLeaseGitHubTargetParams) error
	RecordLeaseScaleSet(ctx context.Context, arg ledgerdb.RecordLeaseScaleSetParams) error
	RecordMigration(ctx context.Context, arg ledgerdb.RecordMigrationParams) error
	RecordNodeRevocation(ctx context.Context, arg ledgerdb.RecordNodeRevocationParams) error
	ReplaceDeniedEnrollment(ctx context.Context, arg ledgerdb.ReplaceDeniedEnrollmentParams) error
	RequestForceRelease(ctx context.Context, arg ledgerdb.RequestForceReleaseParams) error
	ResizeLease(ctx context.Context, arg ledgerdb.ResizeLeaseParams) error
	RetirePendingCompletion(ctx context.Context, arg ledgerdb.RetirePendingCompletionParams) error
	RevokeCert(ctx context.Context, arg ledgerdb.RevokeCertParams) error
	SetAdmission(ctx context.Context, arg ledgerdb.SetAdmissionParams) error
	SetLeasePhase(ctx context.Context, arg ledgerdb.SetLeasePhaseParams) error
	SettleForceTarget(ctx context.Context, arg ledgerdb.SettleForceTargetParams) (sql.Result, error)
	SetReleaseWatermark(ctx context.Context, arg ledgerdb.SetReleaseWatermarkParams) error
	SpendJoinToken(ctx context.Context, arg ledgerdb.SpendJoinTokenParams) (sql.Result, error)
	StartPoolRunner(ctx context.Context, arg ledgerdb.StartPoolRunnerParams) error
	TerminalizeQuarantinedLease(ctx context.Context, arg ledgerdb.TerminalizeQuarantinedLeaseParams) error
	TerminalizeQuarantinedLeaseWithReason(ctx context.Context, arg ledgerdb.TerminalizeQuarantinedLeaseWithReasonParams) error
	TerminateForcedLease(ctx context.Context, arg ledgerdb.TerminateForcedLeaseParams) error
	UpsertCacheBlock(ctx context.Context, arg ledgerdb.UpsertCacheBlockParams) error
	UpsertComputeBarrier(ctx context.Context, arg ledgerdb.UpsertComputeBarrierParams) error
	UpsertIssuedEnrollment(ctx context.Context, arg ledgerdb.UpsertIssuedEnrollmentParams) error
	UpsertNodeInventory(ctx context.Context, arg ledgerdb.UpsertNodeInventoryParams) error
	ContradictPoolRelease(ctx context.Context, node string) (int64, error)
	ContradictWaitingPoolRelease(ctx context.Context, node string) error
	UndoPoolRetirement(ctx context.Context, arg ledgerdb.UndoPoolRetirementParams) (int64, error)
	HandOverPoolRetirement(ctx context.Context, arg ledgerdb.HandOverPoolRetirementParams) error
	RecordPoolClearanceRun(ctx context.Context, arg ledgerdb.RecordPoolClearanceRunParams) (int64, error)
	EndPoolClearanceRun(ctx context.Context, orderID string) error
	ForceClosePoolOrder(ctx context.Context, arg ledgerdb.ForceClosePoolOrderParams) (int64, error)
	ClearPoolReleaseContradiction(ctx context.Context, node string) error
	UpsertNodeCacheStore(ctx context.Context, arg ledgerdb.UpsertNodeCacheStoreParams) (int64, error)
	UpsertNodeRegistration(ctx context.Context, arg ledgerdb.UpsertNodeRegistrationParams) (int64, error)
	SetNodeCustodyHash(ctx context.Context, arg ledgerdb.SetNodeCustodyHashParams) error
	RecordLeaseProvedHolder(ctx context.Context, arg ledgerdb.RecordLeaseProvedHolderParams) (int64, error)
	RecordNodeCustodyHash(ctx context.Context, arg ledgerdb.RecordNodeCustodyHashParams) error
	NoteLostRootAsked(ctx context.Context, arg ledgerdb.NoteLostRootAskedParams) (int64, error)
	FinishLostRoot(ctx context.Context, arg ledgerdb.FinishLostRootParams) (int64, error)
	PruneNodeCustodyHashes(ctx context.Context, node string) error
	UpsertPendingCompletion(ctx context.Context, arg ledgerdb.UpsertPendingCompletionParams) error
	UpsertScaleSet(ctx context.Context, arg ledgerdb.UpsertScaleSetParams) error
	WithdrawNode(ctx context.Context, arg ledgerdb.WithdrawNodeParams) (int64, error)
	RecordNodeUpgradeClaim(ctx context.Context, arg ledgerdb.RecordNodeUpgradeClaimParams) (int64, error)
	CreateEdgeSession(ctx context.Context, arg ledgerdb.CreateEdgeSessionParams) error
	EndEdgeSession(ctx context.Context, arg ledgerdb.EndEdgeSessionParams) (int64, error)
	EndEdgeSessionsOf(ctx context.Context, arg ledgerdb.EndEdgeSessionsOfParams) (int64, error)
	EndAllEdgeSessions(ctx context.Context, arg ledgerdb.EndAllEdgeSessionsParams) (int64, error)
	DeleteEdgeSessionsBefore(ctx context.Context, before string) (int64, error)
	// The GitHub accounts people an issuer signed in have linked (migration 93).
	UpsertEdgeGitHubLink(ctx context.Context, arg ledgerdb.UpsertEdgeGitHubLinkParams) error
	DeleteEdgeGitHubLink(ctx context.Context, arg ledgerdb.DeleteEdgeGitHubLinkParams) (int64, error)
	SetEdgeSessionLink(ctx context.Context, arg ledgerdb.SetEdgeSessionLinkParams) (int64, error)
	EndEdgeSessionsNotLinkedTo(ctx context.Context, arg ledgerdb.EndEdgeSessionsNotLinkedToParams) (int64, error)
	EndStandingEdgeSessionsOf(ctx context.Context, arg ledgerdb.EndStandingEdgeSessionsOfParams) (int64, error)
	RenameEdgeSessionsLinkedTo(ctx context.Context, arg ledgerdb.RenameEdgeSessionsLinkedToParams) (int64, error)
	CreateEdgeToken(ctx context.Context, arg ledgerdb.CreateEdgeTokenParams) error
	RotateEdgeToken(ctx context.Context, arg ledgerdb.RotateEdgeTokenParams) (int64, error)
	EndEdgeToken(ctx context.Context, arg ledgerdb.EndEdgeTokenParams) (int64, error)
	EndEdgeTokensOfSubject(ctx context.Context, arg ledgerdb.EndEdgeTokensOfSubjectParams) (int64, error)
	EndEdgeTokensOfSubjectID(ctx context.Context, arg ledgerdb.EndEdgeTokensOfSubjectIDParams) (int64, error)
	EndAllEdgeTokens(ctx context.Context, arg ledgerdb.EndAllEdgeTokensParams) (int64, error)
	DeleteEdgeTokensBefore(ctx context.Context, before string) (int64, error)
	RetireEdgeToken(ctx context.Context, arg ledgerdb.RetireEdgeTokenParams) error
	DeleteRetiredEdgeTokensOfNoGrant(ctx context.Context) (int64, error)

	// Workspaces and goldens (migration 86).
	ClaimWorkspaceGeneration(ctx context.Context, arg ledgerdb.ClaimWorkspaceGenerationParams) (int64, error)
	ClearWorkspaceIdleWarning(ctx context.Context, id string) error
	CompleteWorkspaceGeneration(ctx context.Context, arg ledgerdb.CompleteWorkspaceGenerationParams) (int64, error)
	InsertGolden(ctx context.Context, arg ledgerdb.InsertGoldenParams) error
	MarkGoldenShared(ctx context.Context, id string) error
	InsertWorkspace(ctx context.Context, arg ledgerdb.InsertWorkspaceParams) error
	InsertWorkspaceCompute(ctx context.Context, arg ledgerdb.InsertWorkspaceComputeParams) error
	InsertWorkspaceGeneration(ctx context.Context, arg ledgerdb.InsertWorkspaceGenerationParams) error
	InsertWorkspaceView(ctx context.Context, arg ledgerdb.InsertWorkspaceViewParams) error
	InvalidateWorkspaceGenerations(ctx context.Context, arg ledgerdb.InvalidateWorkspaceGenerationsParams) (int64, error)
	MarkWorkspaceIdleWarned(ctx context.Context, arg ledgerdb.MarkWorkspaceIdleWarnedParams) (int64, error)
	RecordGoldenEvidence(ctx context.Context, arg ledgerdb.RecordGoldenEvidenceParams) (int64, error)
	RecordGoldenRevision(ctx context.Context, arg ledgerdb.RecordGoldenRevisionParams) (int64, error)
	RecordGoldenChrome(ctx context.Context, arg ledgerdb.RecordGoldenChromeParams) (int64, error)
	RecordGoldenPasskeys(ctx context.Context, arg ledgerdb.RecordGoldenPasskeysParams) (int64, error)
	ForgetGoldenPasskeys(ctx context.Context, id string) (int64, error)
	EnsureGoldenRebuild(ctx context.Context, arg ledgerdb.EnsureGoldenRebuildParams) error
	RecordGoldenRebuildPoll(ctx context.Context, arg ledgerdb.RecordGoldenRebuildPollParams) (int64, error)
	QueueGoldenRebuild(ctx context.Context, arg ledgerdb.QueueGoldenRebuildParams) (int64, error)
	StartGoldenRebuild(ctx context.Context, arg ledgerdb.StartGoldenRebuildParams) (int64, error)
	SettleGoldenRebuild(ctx context.Context, arg ledgerdb.SettleGoldenRebuildParams) (int64, error)
	RefuseGoldenRebuild(ctx context.Context, arg ledgerdb.RefuseGoldenRebuildParams) (int64, error)
	DropGoldenRebuild(ctx context.Context, arg ledgerdb.DropGoldenRebuildParams) (int64, error)
	InsertGoldenRequest(ctx context.Context, arg ledgerdb.InsertGoldenRequestParams) error
	StartGoldenRequest(ctx context.Context, arg ledgerdb.StartGoldenRequestParams) (int64, error)
	CloseGoldenRequest(ctx context.Context, arg ledgerdb.CloseGoldenRequestParams) (int64, error)
	RecordNodeWorkspaceCapability(ctx context.Context, arg ledgerdb.RecordNodeWorkspaceCapabilityParams) error
	RecordWorkspaceActivity(ctx context.Context, arg ledgerdb.RecordWorkspaceActivityParams) (int64, error)
	SetWorkspaceTokenRefusal(ctx context.Context, arg ledgerdb.SetWorkspaceTokenRefusalParams) (int64, error)
	SetWorkspaceSecretsRefusal(ctx context.Context, arg ledgerdb.SetWorkspaceSecretsRefusalParams) (int64, error)
	SetWorkspaceHomePersistRefusal(ctx context.Context, arg ledgerdb.SetWorkspaceHomePersistRefusalParams) (int64, error)
	SetWorkspaceRemovalRefusal(ctx context.Context, arg ledgerdb.SetWorkspaceRemovalRefusalParams) (int64, error)
	SetWorkspaceSuspendRefusal(ctx context.Context, arg ledgerdb.SetWorkspaceSuspendRefusalParams) (int64, error)
	SetWorkspaceStartWaiting(ctx context.Context, arg ledgerdb.SetWorkspaceStartWaitingParams) (int64, error)
	ClearWorkspaceStartWaiting(ctx context.Context, id string) (int64, error)
	SetWorkspaceEgressClosed(ctx context.Context, arg ledgerdb.SetWorkspaceEgressClosedParams) (int64, error)
	ClearWorkspaceEgressClosed(ctx context.Context, arg ledgerdb.ClearWorkspaceEgressClosedParams) (int64, error)
	SetWorkspaceSuspendHolders(ctx context.Context, arg ledgerdb.SetWorkspaceSuspendHoldersParams) (int64, error)
	RecoverWorkspace(ctx context.Context, arg ledgerdb.RecoverWorkspaceParams) (int64, error)
	SetWorkspaceGenerationEndedHolders(ctx context.Context, arg ledgerdb.SetWorkspaceGenerationEndedHoldersParams) (int64, error)
	SetWorkspaceClone(ctx context.Context, arg ledgerdb.SetWorkspaceCloneParams) (int64, error)
	RecordWorkspaceVolumeBytes(ctx context.Context, arg ledgerdb.RecordWorkspaceVolumeBytesParams) (int64, error)
	RecordGoldenDiskBytes(ctx context.Context, arg ledgerdb.RecordGoldenDiskBytesParams) (int64, error)
	RecordGoldenDiskBytesByBuilder(ctx context.Context, arg ledgerdb.RecordGoldenDiskBytesByBuilderParams) (int64, error)
	RecordGoldenStoreListing(ctx context.Context, arg ledgerdb.RecordGoldenStoreListingParams) error
	MarkGoldenListingUnread(ctx context.Context, arg ledgerdb.MarkGoldenListingUnreadParams) (int64, error)
	MarkFailedFamilyPresent(ctx context.Context, arg ledgerdb.MarkFailedFamilyPresentParams) (int64, error)
	SettleFailedFamily(ctx context.Context, arg ledgerdb.SettleFailedFamilyParams) (int64, error)
	RecordGoldenRootSize(ctx context.Context, arg ledgerdb.RecordGoldenRootSizeParams) error
	FailGoldenForRoot(ctx context.Context, arg ledgerdb.FailGoldenForRootParams) (int64, error)
	NoteGoldenBuilding(ctx context.Context, arg ledgerdb.NoteGoldenBuildingParams) (int64, error)
	FailPlacedGoldenBuild(ctx context.Context, arg ledgerdb.FailPlacedGoldenBuildParams) (int64, error)
	ClearFailedFamilyOwed(ctx context.Context, id string) (int64, error)
	RecheckWorkspaceReservation(ctx context.Context, arg ledgerdb.RecheckWorkspaceReservationParams) error
	SetWorkspaceCheckoutBranch(ctx context.Context, arg ledgerdb.SetWorkspaceCheckoutBranchParams) (int64, error)
	SetWorkspaceHomeUnsettled(ctx context.Context, arg ledgerdb.SetWorkspaceHomeUnsettledParams) (int64, error)
	SetWorkspaceConversationHome(ctx context.Context, arg ledgerdb.SetWorkspaceConversationHomeParams) (int64, error)
	SwitchWorkspaceConversation(ctx context.Context, arg ledgerdb.SwitchWorkspaceConversationParams) (int64, error)
	RestoreWorkspaceConversation(ctx context.Context, arg ledgerdb.RestoreWorkspaceConversationParams) (int64, error)
	RecordPastWorkspaceConversation(ctx context.Context, arg ledgerdb.RecordPastWorkspaceConversationParams) error
	ForgetPastWorkspaceConversation(ctx context.Context, arg ledgerdb.ForgetPastWorkspaceConversationParams) (int64, error)
	SetPastConversationsHomeUnsettled(ctx context.Context, arg ledgerdb.SetPastConversationsHomeUnsettledParams) (int64, error)
	RequestWorkspace(ctx context.Context, arg ledgerdb.RequestWorkspaceParams) (int64, error)
	SetGoldenState(ctx context.Context, arg ledgerdb.SetGoldenStateParams) (int64, error)
	InsertGoldenBuildOutput(ctx context.Context, arg ledgerdb.InsertGoldenBuildOutputParams) error
	SetWorkspaceComputePhase(ctx context.Context, arg ledgerdb.SetWorkspaceComputePhaseParams) (int64, error)
	RecordWorkspaceDispatch(ctx context.Context, arg ledgerdb.RecordWorkspaceDispatchParams) error
	InsertWorkspaceDestroyProof(ctx context.Context, arg ledgerdb.InsertWorkspaceDestroyProofParams) error
	InsertLostWorkspaceStore(ctx context.Context, arg ledgerdb.InsertLostWorkspaceStoreParams) error
	EndLostWorkspaceStores(ctx context.Context, arg ledgerdb.EndLostWorkspaceStoresParams) (int64, error)
	SetWorkspaceGenerationState(ctx context.Context, arg ledgerdb.SetWorkspaceGenerationStateParams) (int64, error)
	SetWorkspaceState(ctx context.Context, arg ledgerdb.SetWorkspaceStateParams) (int64, error)
	SetWorkspaceViewState(ctx context.Context, arg ledgerdb.SetWorkspaceViewStateParams) (int64, error)
	UpsertGoldenCopy(ctx context.Context, arg ledgerdb.UpsertGoldenCopyParams) error
	ForgetGoldenCopy(ctx context.Context, arg ledgerdb.ForgetGoldenCopyParams) (int64, error)
	UpsertNodeFingerprint(ctx context.Context, arg ledgerdb.UpsertNodeFingerprintParams) error
	DeleteNodeFingerprintsFor(ctx context.Context, image string) error

	// EFS homes (migration 104, #1176).
	InsertEFSHomeOwner(ctx context.Context, arg ledgerdb.InsertEFSHomeOwnerParams) error
	UpsertEFSHomeAccessPoint(ctx context.Context, arg ledgerdb.UpsertEFSHomeAccessPointParams) error

	// Workspace compute homes (migration 112, #1157, #1214).
	InsertComputeHome(ctx context.Context, arg ledgerdb.InsertComputeHomeParams) error
	MarkComputeHomeRevoked(ctx context.Context, arg ledgerdb.MarkComputeHomeRevokedParams) (int64, error)
	ReoweComputeHome(ctx context.Context, arg ledgerdb.ReoweComputeHomeParams) (int64, error)
	// Home removals (migration 153, #1465).
	InsertHomeRemoval(ctx context.Context, arg ledgerdb.InsertHomeRemovalParams) error
	FinishHomeRemoval(ctx context.Context, arg ledgerdb.FinishHomeRemovalParams) (int64, error)
	AbandonHomeRemoval(ctx context.Context, arg ledgerdb.AbandonHomeRemovalParams) (int64, error)
	NoteHomeRemoval(ctx context.Context, arg ledgerdb.NoteHomeRemovalParams) (int64, error)
	AttemptHomeRemoval(ctx context.Context, arg ledgerdb.AttemptHomeRemovalParams) (int64, error)
	MarkHomeRemovalEmptied(ctx context.Context, arg ledgerdb.MarkHomeRemovalEmptiedParams) (int64, error)
	ClaimHomeRemovalDeleting(ctx context.Context, arg ledgerdb.ClaimHomeRemovalDeletingParams) (int64, error)
	ClaimCephFSHomeRemovalDeleting(ctx context.Context, arg ledgerdb.ClaimCephFSHomeRemovalDeletingParams) (int64,
		error)
	ClaimHomeRemovalRun(ctx context.Context, arg ledgerdb.ClaimHomeRemovalRunParams) (int64, error)
	InsertHomeRemovalEvent(ctx context.Context, arg ledgerdb.InsertHomeRemovalEventParams) error
	AbandonHomeRemovalHeld(ctx context.Context, arg ledgerdb.AbandonHomeRemovalHeldParams) (int64, error)
	NoteHomeRemovalOfRun(ctx context.Context, arg ledgerdb.NoteHomeRemovalOfRunParams) (int64, error)
	FinishHomeRemovalOfRun(ctx context.Context, arg ledgerdb.FinishHomeRemovalOfRunParams) (int64, error)
	// Browser sessions' recorded hosts (migration 154, #1587).
	SetApplicationHostRecording(ctx context.Context, arg ledgerdb.SetApplicationHostRecordingParams) error
	ClearApplicationHostRecording(ctx context.Context, applicationID string) (int64, error)
	InsertBrowserSessionHostRecord(ctx context.Context, arg ledgerdb.InsertBrowserSessionHostRecordParams) error
	InsertBrowserSessionEgressProbe(ctx context.Context, arg ledgerdb.InsertBrowserSessionEgressProbeParams) (int64, error)
	RecordBrowserSessionEgress(ctx context.Context, arg ledgerdb.RecordBrowserSessionEgressParams) (int64, error)
	ForgetBrowserSessionEgressBefore(ctx context.Context, arg ledgerdb.ForgetBrowserSessionEgressBeforeParams) (int64, error)
	RecordNodeEgress(ctx context.Context, arg ledgerdb.RecordNodeEgressParams) error
	SetBrowserContextStrict(ctx context.Context, arg ledgerdb.SetBrowserContextStrictParams) (int64, error)
	PinBrowserContextEgress(ctx context.Context, arg ledgerdb.PinBrowserContextEgressParams) (int64, error)
	MarkBrowserSessionHostsAsked(ctx context.Context, arg ledgerdb.MarkBrowserSessionHostsAskedParams) (int64, error)
	UnmarkBrowserSessionHostsAsked(ctx context.Context, sessionID string) (int64, error)
	SettleBrowserSessionHostRecord(ctx context.Context, arg ledgerdb.SettleBrowserSessionHostRecordParams) (int64, error)
	InsertBrowserSessionHost(ctx context.Context, arg ledgerdb.InsertBrowserSessionHostParams) error
	ForgetBrowserSessionHostsBefore(ctx context.Context, arg ledgerdb.ForgetBrowserSessionHostsBeforeParams) (int64, error)
	ForgetBrowserSessionHostRecordsBefore(ctx context.Context,
		arg ledgerdb.ForgetBrowserSessionHostRecordsBeforeParams) (int64, error)
	// EFS home probes (migration 110, #1184).
	UpsertEFSHomeProbe(ctx context.Context, arg ledgerdb.UpsertEFSHomeProbeParams) (int64, error)

	// Sealing (migration 90).
	InsertSealingDataKey(ctx context.Context, arg ledgerdb.InsertSealingDataKeyParams) error
	InsertSealingEvent(ctx context.Context, arg ledgerdb.InsertSealingEventParams) error
	// Workspace secrets (migration 95, #1008).
	DeleteWorkspaceSecretRepositories(ctx context.Context, secretID string) error
	InsertWorkspaceSecret(ctx context.Context, arg ledgerdb.InsertWorkspaceSecretParams) error
	InsertWorkspaceSecretEvent(ctx context.Context, arg ledgerdb.InsertWorkspaceSecretEventParams) error
	// Workspace secrets' outside sources (migration 99, #1008).
	InsertWorkspaceSecretSource(ctx context.Context, arg ledgerdb.InsertWorkspaceSecretSourceParams) error
	RemoveWorkspaceSecretSource(ctx context.Context, arg ledgerdb.RemoveWorkspaceSecretSourceParams) (int64, error)
	SetWorkspaceSecretSourceSync(ctx context.Context, arg ledgerdb.SetWorkspaceSecretSourceSyncParams) (int64, error)
	StaleSourceDeclarations(ctx context.Context, arg ledgerdb.StaleSourceDeclarationsParams) (int64, error)
	MarkWorkspaceSecretCurrent(ctx context.Context, arg ledgerdb.MarkWorkspaceSecretCurrentParams) (int64, error)
	SetWorkspaceSecretSourceToken(ctx context.Context, arg ledgerdb.SetWorkspaceSecretSourceTokenParams) (int64, error)
	BumpWorkspaceSecretSource(ctx context.Context, id string) (int64, error)
	InsertWorkspaceSecretRepositories(ctx context.Context, arg ledgerdb.InsertWorkspaceSecretRepositoriesParams) error
	RemoveWorkspaceSecret(ctx context.Context, arg ledgerdb.RemoveWorkspaceSecretParams) (int64, error)
	SetWorkspaceSecretPolicy(ctx context.Context, arg ledgerdb.SetWorkspaceSecretPolicyParams) (int64, error)
	SetWorkspaceSecretValue(ctx context.Context, arg ledgerdb.SetWorkspaceSecretValueParams) (int64, error)
	InsertSealingKey(ctx context.Context, arg ledgerdb.InsertSealingKeyParams) error
	RewrapSealingDataKey(ctx context.Context, arg ledgerdb.RewrapSealingDataKeyParams) (int64, error)
	SetSealingKeyState(ctx context.Context, arg ledgerdb.SetSealingKeyStateParams) (int64, error)
	ShredSealingDataKey(ctx context.Context, arg ledgerdb.ShredSealingDataKeyParams) (int64, error)
	CreateApplication(ctx context.Context, arg ledgerdb.CreateApplicationParams) error
	SetApplicationQuotas(ctx context.Context, arg ledgerdb.SetApplicationQuotasParams) (int64, error)
	SetApplicationEmbedOrigins(ctx context.Context, arg ledgerdb.SetApplicationEmbedOriginsParams) (int64, error)
	SetApplicationAllowedHosts(ctx context.Context, arg ledgerdb.SetApplicationAllowedHostsParams) (int64, error)
	RemoveApplication(ctx context.Context, arg ledgerdb.RemoveApplicationParams) (int64, error)
	CreateApplicationKey(ctx context.Context, arg ledgerdb.CreateApplicationKeyParams) error
	RevokeApplicationKey(ctx context.Context, arg ledgerdb.RevokeApplicationKeyParams) (int64, error)
	RevokeApplicationKeysOf(ctx context.Context, arg ledgerdb.RevokeApplicationKeysOfParams) (int64, error)
	TouchApplicationKey(ctx context.Context, arg ledgerdb.TouchApplicationKeyParams) (int64, error)
	DeleteApplicationKeysBefore(ctx context.Context, before string) (int64, error)
	CreateApplicationEvent(ctx context.Context, arg ledgerdb.CreateApplicationEventParams) error
	AddApplicationEventUse(ctx context.Context, arg ledgerdb.AddApplicationEventUseParams) error
	RecordApplicationKeyUses(ctx context.Context, arg ledgerdb.RecordApplicationKeyUsesParams) error
	ForgetApplicationAuditBefore(ctx context.Context, arg ledgerdb.ForgetApplicationAuditBeforeParams) (int64,
		error)
	// Applications' events and webhooks (migration 121, #1028).
	NextApplicationEventSeq(ctx context.Context, applicationID string) (int64, error)
	InsertApplicationEvent(ctx context.Context, arg ledgerdb.InsertApplicationEventParams) error
	DeleteApplicationEventsBefore(ctx context.Context, before string) (int64, error)
	InsertApplicationWebhook(ctx context.Context, arg ledgerdb.InsertApplicationWebhookParams) error
	UpdateApplicationWebhook(ctx context.Context, arg ledgerdb.UpdateApplicationWebhookParams) (int64, error)
	DeleteApplicationWebhook(ctx context.Context, applicationID string) (int64, error)
	InsertApplicationWebhookDelivery(ctx context.Context, arg ledgerdb.InsertApplicationWebhookDeliveryParams) error
	RetryApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.RetryApplicationWebhookDeliveriesParams) (int64, error)
	GiveUpSpentApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.GiveUpSpentApplicationWebhookDeliveriesParams) (int64, error)
	SettleApplicationWebhookDelivery(ctx context.Context, arg ledgerdb.SettleApplicationWebhookDeliveryParams) (int64,
		error)
	GiveUpApplicationWebhookDelivery(ctx context.Context, arg ledgerdb.GiveUpApplicationWebhookDeliveryParams) (int64,
		error)
	GiveUpApplicationWebhookDeliveriesBefore(ctx context.Context,
		arg ledgerdb.GiveUpApplicationWebhookDeliveriesBeforeParams) (int64, error)
	RestartApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.RestartApplicationWebhookDeliveriesParams) (int64, error)
	PostponeApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.PostponeApplicationWebhookDeliveriesParams) (int64, error)
	WakeApplicationWebhookDeliveries(ctx context.Context,
		arg ledgerdb.WakeApplicationWebhookDeliveriesParams) (int64, error)
	WakeApplicationWebhookDelivery(ctx context.Context,
		arg ledgerdb.WakeApplicationWebhookDeliveryParams) (int64, error)
	FailApplicationWebhookDeliveriesOf(ctx context.Context,
		arg ledgerdb.FailApplicationWebhookDeliveriesOfParams) (int64, error)
	DeleteSettledApplicationWebhookDeliveriesBefore(ctx context.Context, before string) (int64, error)
	MarkBrowserLiveViewOpened(ctx context.Context, arg ledgerdb.MarkBrowserLiveViewOpenedParams) (int64, error)
	InsertBrowserSession(ctx context.Context, arg ledgerdb.InsertBrowserSessionParams) error
	SetBrowserSession(ctx context.Context, arg ledgerdb.SetBrowserSessionParams) (int64, error)
	UpsertBrowserKeepAlive(ctx context.Context, arg ledgerdb.UpsertBrowserKeepAliveParams) error
	SetBrowserKeepAliveState(ctx context.Context, arg ledgerdb.SetBrowserKeepAliveStateParams) (int64, error)
	RefuseBrowserKeepAliveSlot(ctx context.Context, arg ledgerdb.RefuseBrowserKeepAliveSlotParams) error
	DeleteBrowserKeepAlive(ctx context.Context, contextID string) (int64, error)
	DeleteBrowserKeepAlivesOfApplication(ctx context.Context, applicationID string) error
	InsertBrowserKeepAliveRun(ctx context.Context, arg ledgerdb.InsertBrowserKeepAliveRunParams) error
	SetBrowserKeepAliveRunAnswer(ctx context.Context, arg ledgerdb.SetBrowserKeepAliveRunAnswerParams) (int64, error)
	EndBrowserKeepAliveRun(ctx context.Context, arg ledgerdb.EndBrowserKeepAliveRunParams) (int64, error)
	PruneBrowserKeepAliveRuns(ctx context.Context, before string) error
	InsertWorkspaceSchedule(ctx context.Context, arg ledgerdb.InsertWorkspaceScheduleParams) error
	SetWorkspaceSchedule(ctx context.Context, arg ledgerdb.SetWorkspaceScheduleParams) (int64, error)
	PauseWorkspaceSchedulesOfCredential(ctx context.Context,
		arg ledgerdb.PauseWorkspaceSchedulesOfCredentialParams) ([]string, error)
	PauseWorkspaceSchedulesOfCredentialKind(ctx context.Context,
		arg ledgerdb.PauseWorkspaceSchedulesOfCredentialKindParams) ([]string, error)
	PauseUnreadableWorkspaceSchedule(ctx context.Context, arg ledgerdb.PauseUnreadableWorkspaceScheduleParams) (int64,
		error)
	InsertWorkspaceScheduleRun(ctx context.Context, arg ledgerdb.InsertWorkspaceScheduleRunParams) error
	SetWorkspaceScheduleRun(ctx context.Context, arg ledgerdb.SetWorkspaceScheduleRunParams) (int64, error)
	InsertWorkspaceTask(ctx context.Context, arg ledgerdb.InsertWorkspaceTaskParams) error
	DeleteWorkspaceTask(ctx context.Context, workspaceID string) error
	FenceWorkspaceComputeUnsent(ctx context.Context, id string) (int64, error)
	InsertWorkspaceTaskRequest(ctx context.Context, arg ledgerdb.InsertWorkspaceTaskRequestParams) error
	DecideWorkspaceTaskRequest(ctx context.Context, arg ledgerdb.DecideWorkspaceTaskRequestParams) (int64, error)
	RecordBrowserSessionActivity(ctx context.Context, arg ledgerdb.RecordBrowserSessionActivityParams) (int64, error)
	RecordNodeBrowserCapability(ctx context.Context, arg ledgerdb.RecordNodeBrowserCapabilityParams) error
	RecordNodeGuestImages(ctx context.Context, arg ledgerdb.RecordNodeGuestImagesParams) error
	InsertBrowserContext(ctx context.Context, arg ledgerdb.InsertBrowserContextParams) error
	SetBrowserContextReady(ctx context.Context, arg ledgerdb.SetBrowserContextReadyParams) (int64, error)
	MarkBrowserContextDeleted(ctx context.Context, arg ledgerdb.MarkBrowserContextDeletedParams) (int64, error)
	MarkApplicationBrowserContextsDeleted(ctx context.Context,
		arg ledgerdb.MarkApplicationBrowserContextsDeletedParams) (int64, error)
	ShredApplicationBrowserContextDataKeys(ctx context.Context, applicationID string) (int64, error)
	RemoveDeletedBrowserContext(ctx context.Context, contextID string) (int64, error)
	InsertBrowserContextVersion(ctx context.Context, arg ledgerdb.InsertBrowserContextVersionParams) error
	RecordBrowserContextVersionSaved(ctx context.Context,
		arg ledgerdb.RecordBrowserContextVersionSavedParams) (int64, error)
	ExtendBrowserContextSave(ctx context.Context, arg ledgerdb.ExtendBrowserContextSaveParams) (int64, error)
	SettleBrowserContextVersion(ctx context.Context, arg ledgerdb.SettleBrowserContextVersionParams) (int64, error)
	FailSavingVersionOfSession(ctx context.Context, arg ledgerdb.FailSavingVersionOfSessionParams) (int64, error)
	EndBrowserSessionPersist(ctx context.Context, id string) (int64, error)
	SupersedeBrowserContextVersion(ctx context.Context, arg ledgerdb.SupersedeBrowserContextVersionParams) (int64,
		error)
	MarkBrowserContextBlobGone(ctx context.Context, arg ledgerdb.MarkBrowserContextBlobGoneParams) (int64, error)
	MarkBrowserContextBlobAttemptFailed(ctx context.Context, arg ledgerdb.MarkBrowserContextBlobAttemptFailedParams) (int64, error)
	RemoveGoneBrowserContextVersions(ctx context.Context) (int64, error)
	InsertBrowserLiveView(ctx context.Context, arg ledgerdb.InsertBrowserLiveViewParams) error
	DeleteRevokedBrowserLiveViewsOfSession(ctx context.Context,
		arg ledgerdb.DeleteRevokedBrowserLiveViewsOfSessionParams) (int64, error)
	DeleteBrowserLiveViewsOfSession(ctx context.Context, sessionID string) (int64, error)
	RevokeBrowserLiveView(ctx context.Context, arg ledgerdb.RevokeBrowserLiveViewParams) (int64, error)
	// Workspace shares (migration 117, #1322).
	InsertWorkspaceShare(ctx context.Context, arg ledgerdb.InsertWorkspaceShareParams) error
	SetWorkspaceShareRole(ctx context.Context, arg ledgerdb.SetWorkspaceShareRoleParams) (int64, error)
	DeleteWorkspaceShare(ctx context.Context, arg ledgerdb.DeleteWorkspaceShareParams) (int64, error)
	InsertWorkspaceShareEvent(ctx context.Context, arg ledgerdb.InsertWorkspaceShareEventParams) error
}

// The generated set must satisfy the whole contract. A query renamed or removed
// in a .sql file fails here, at compile time, rather than at the call site.
var _ WriteOps = (*ledgerdb.Queries)(nil)

// WriteQueries binds the generated set to a write transaction.
//
// IT GRANTS NO AUTHORITY THE CALLER DID NOT ALREADY HAVE, which is why exporting
// it is safe: whatever a *sql.Tx can do, it can do without this. What it adds is
// the read/write split and one place that lists every query.
//
// IT DOES NOT PROVE THE TRANSACTION CAME FROM DB.Tx, and the difference is worth
// stating rather than implying. In practice DB.Tx is the only source in this
// program -- it is what has taken the process lock, begun IMMEDIATE, consulted the
// maintenance fence and installed the busy retry -- but nothing in the type says
// so, and a caller that opened its own handle could begin its own transaction. The
// driver import that would need is confined to this package by depguard, and every
// statement such a caller made would be reported by the rawsql analyzer, so the
// bypass is guarded elsewhere rather than here.
func WriteQueries(tx *sql.Tx) WriteOps { return ledgerdb.New(tx) }

// ReadQueries binds the read half to anything that can answer a query.
//
// It takes Querier rather than a concrete type so it serves all three readers:
// the query-only pool inside View, a read transaction, and the bare *sql.DB the
// Peek functions open over a ledger file they must not migrate or create.
//
// It returns ReadOps rather than WriteOps, so a caller handed a read handle --
// including one in internal/alloc or internal/rollout -- has no mutation in its
// method set at all. That is the compile-time half; readOnlyDBTX underneath is
// the runtime half.
//
// WHAT IT GUARANTEES IS THE METHOD SET, NOT THE POOL, and the difference matters
// because a *sql.Tx satisfies Querier: a caller inside DB.Tx may legitimately
// bind this to the WRITE connection, which is what a read that must happen inside
// a write transaction needs. Nothing can mutate through it either way.
func ReadQueries(q Querier) ReadOps { return ledgerdb.New(readOnlyDBTX{q: q}) }

// readOnlyDBTX presents a Querier as the interface generated code expects.
//
// The two refusals are the substance. sqlc needs Exec and Prepare on its DBTX
// whether or not any query uses them, and supplying the reader pool directly
// would satisfy both from a *sql.DB that can, at the driver level, do anything.
// query_only(ON) would refuse the write eventually; refusing it here means the
// diagnostic names the layer that made the mistake.
//
// WHAT IT DOES NOT COVER, because assuming otherwise is the mistake to avoid: a
// DML statement declared `:one` or `:many`. `UPDATE … RETURNING` is dispatched
// through QueryRowContext, which this forwards, so the sentinel never fires and
// query_only is what refuses it — measured, as "attempt to write a readonly
// database (8)". Sniffing the SQL text here to catch that would be a second,
// weaker parser of statements billet already has a real classification for, so
// the guarantee is layered instead: TestReadOpsHoldsExactlyTheQueriesThatOnlyRead
// classifies every query from the FIRST KEYWORD of its .sql source and refuses to
// let a mutation be listed in ReadOps at all.
type readOnlyDBTX struct{ q Querier }

func (readOnlyDBTX) ExecContext(_ context.Context, _ string, _ ...any) (sql.Result, error) {
	return nil, errReadOnlyHandle
}

func (readOnlyDBTX) PrepareContext(_ context.Context, _ string) (*sql.Stmt, error) {
	return nil, errReadOnlyHandle
}

func (r readOnlyDBTX) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	//billet:ignore rawsql // forwards a statement sqlc generated; the text is not this package's
	return r.q.QueryContext(ctx, query, args...)
}

func (r readOnlyDBTX) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	//billet:ignore rawsql // forwards a statement sqlc generated; the text is not this package's
	return r.q.QueryRowContext(ctx, query, args...)
}

// boolInt and intBool convert billet's booleans to the 0/1 the ledger stores.
//
// EXPLICIT RATHER THAN AN sqlc OVERRIDE. The columns are INTEGER NOT NULL with
// CHECK (x IN (0,1)) in STRICT tables, and the driver has always done this
// conversion implicitly; doing it here makes it visible at the seam that has to
// get it right. A go_type override in sqlc.yaml would put the mapping in a file
// nobody reads while editing the adapter, and a wrong one is silent.
func boolInt(b bool) int64 {
	if b {
		return 1
	}

	return 0
}

func intBool(n int64) bool { return n != 0 }
