package api_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/guestagentstate"
	billetlease "github.com/billet-dev/billet/internal/lease"
	"github.com/billet-dev/billet/internal/rightsize"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacesecret"
)

// documentEnums is each schema's members' enums in the API's own document, by "schema.member".
func documentEnums(t *testing.T) map[string][]string {
	t.Helper()

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum  []string `json:"enum"`
					Items struct {
						Enum []string `json:"enum"`
					} `json:"items"`
					AnyOf []struct {
						Enum []string `json:"enum"`
					} `json:"anyOf"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for name, schema := range doc.Components.Schemas {
		for member, p := range schema.Properties {
			switch {
			case len(p.Enum) > 0:
				out[name+"."+member] = slices.Sorted(slices.Values(p.Enum))
			case len(p.Items.Enum) > 0:
				// AN ARRAY'S MEMBER is named by its items' enum.
				out[name+"."+member] = slices.Sorted(slices.Values(p.Items.Enum))
			case len(p.AnyOf) > 0 && len(p.AnyOf[0].Enum) > 0:
				// A NULLABLE MEMBER (a pointer, an edit's) is named by its first variant's enum.
				out[name+"."+member] = slices.Sorted(slices.Values(p.AnyOf[0].Enum))
			}
		}
	}

	return out
}

// words is a closed set's values as plain strings, sorted, with extra beside them.
func words[T ~string](set []T, extra ...string) []string {
	out := slices.Clone(extra)
	for _, v := range set {
		out = append(out, string(v))
	}
	slices.Sort(out)

	return out
}

// THE API'S CLOSED MEMBERS ARE THEIR SOURCES' OWN SETS (#1328): each member the document names holds exactly
// the values of the closed set billet answers it from, both ways. A value the source may hold that the
// document does not name would fail the API's own check of its answer; one the document names that no source
// holds is a word no client will ever see.
func TestTheAPIsClosedMembersAreTheirSourcesSets(t *testing.T) {
	t.Parallel()

	enums := documentEnums(t)
	for member, source := range map[string][]string{
		// store_lost is the API's own word for a destroy that ended without discarding its checkout (#1085).
		"apiwire.WorkspaceResponse.state": words(workspace.States(), workspace.StoreLostState),
		// Empty is no clone asked, as for a fork.
		"apiwire.WorkspaceResponse.clone":       words(workspace.CloneStates(), ""),
		"apiwire.WaitingTask.state":             words(workspace.TaskRequestStates()),
		"apiwire.GoldenRequest.state":           words(workspace.GoldenRequestStates()),
		"apiwire.RepositoryGoldenRequest.state": words(workspace.GoldenRequestStates()),
		"api.ErrorBody.quota":                   words(append(application.QuotaNames(), schedule.RefusedQuotaNames()...)),
		"api.AuditRecordResponse.kind":          words(append(slices.Clone(application.Events), application.AuditEvents...)),
		"api.AuditRecordResponse.actor":         words(application.ActorClasses()),
		// THE SCHEDULES' (#2111), internal/schedule's sets and a removal's detail internal/workspace's.
		"apiwire.RunResponse.state":                words(schedule.RunStates()),
		"apiwire.RunResponse.outcome":              words(schedule.Outcomes()),
		"apiwire.RunResponse.reason":               words(schedule.Reasons()),
		"apiwire.RunResponse.branch_pushed":        words(schedule.BranchPushes()),
		"apiwire.RunResponse.pr_by":                words(schedule.PRBys()),
		"apiwire.RunResponse.publish":              words(schedule.Publishes()),
		"apiwire.RunResponse.publish_detail":       words(schedule.PublishDetails()),
		"apiwire.RunResponse.removal":              words(schedule.Removals()),
		"apiwire.RunResponse.removal_detail":       words(workspace.RemovalRefusals()),
		"apiwire.RunResponse.suspension":           words(schedule.Suspensions()),
		"apiwire.ScheduleResponse.agent":           words(schedule.Agents()),
		"apiwire.ScheduleRequest.agent":            words(schedule.Agents()),
		"apiwire.ScheduleResponse.permission_mode": words(schedule.PermissionModes()),
		// A request saves only what Settable admits; default is an older schedule's alone.
		"apiwire.ScheduleRequest.permission_mode": words(settable()),
		"apiwire.ScheduleEdit.permission_mode":    words(settable()),
		// What the controller records of the guest's words.
		"apiwire.RunResponse.agent_state": words([]guestagentstate.State{guestagentstate.StateWorking,
			guestagentstate.StateWaiting, guestagentstate.StateFinished}),
		"apiwire.ScheduleResponse.end":  words(schedule.EndPolicies()),
		"apiwire.ScheduleRequest.end":   words(schedule.EndPolicies()),
		"apiwire.ScheduleEdit.end":      words(schedule.EndPolicies()),
		"apiwire.ScheduleRule.unit":     words(schedule.Units()),
		"apiwire.ScheduleRule.position": words(schedule.Positions()),
		"apiwire.ScheduleRule.day":      words(schedule.DayKinds()),
		"apiwire.ScheduleRule.days": words(slices.DeleteFunc(schedule.DayKinds(), func(k schedule.DayKind) bool {
			return k == schedule.KindDay || k == schedule.KindWeekday
		})),
		// THE API'S OWN (#2111): rightsize's, a secret's, the fleet's, the session's and an alert's.
		"api.RightsizeJob.recommendation": words(rightsize.Recommendations()),
		"api.RightsizeJob.confidence":     words(rightsize.Confidences()),
		"api.RightsizeJob.memory_source":  words(rightsize.MemorySources()),
		"api.SecretDeclaration.scope": words([]workspacesecret.ScopeKind{workspacesecret.ScopeOwner,
			workspacesecret.ScopeRepository}),
		"api.DeclareSecretBody.scope": words([]workspacesecret.ScopeKind{workspacesecret.ScopeOwner,
			workspacesecret.ScopeRepository}),
		"api.SecretDeclaration.source":      words(alloc.SecretSources()),
		"api.SecretDeclaration.value_state": words(alloc.SecretValueStates()),
		// A breaker that is closed names no reason.
		"api.FleetStore.reason":    words(billetlease.CacheStoreReasons(), ""),
		"api.SessionResponse.kind": words([]webauth.Kind{webauth.KindGitHub, webauth.KindOIDC}),
		"api.AlertNotice.state":    words(alloc.AlertNoticeStates()),
		// THE LAST (#2111): a workspace's request, role and share's grantee, a task's permission mode, the
		// caches (each answered empty where nothing was recorded), the energy's attribution and a prediction's
		// level.
		"apiwire.WorkspaceResponse.request": words(workspace.Requests()),
		"apiwire.WorkspaceResponse.role": words([]workspace.Role{workspace.BasisOwner, workspace.RoleViewer,
			workspace.RoleCollaborator}),
		"apiwire.WorkspaceShare.grantee": words([]workspace.GranteeKind{workspace.GranteePerson,
			workspace.GranteeWriters}),
		"apiwire.CreateWorkspaceRequest.permission_mode": words(settable()),
		"apiwire.GiveTaskRequest.permission_mode":        words(settable()),
		"apiwire.GiveTaskResponse.permission_mode":       words(settable()),
		"apiwire.WaitingTask.permission_mode":            words(settable(), ""),
		"apiwire.ConfirmTaskResponse.permission_mode":    words(settable()),
		"api.CacheSummary.image":                         words(billetlease.ImageCaches(), ""),
		"api.CacheSummary.actions":                       words(billetlease.ActionsCaches(), ""),
		"api.CacheSummary.sticky":                        words(billetlease.BuildCacheOutcomes(), ""),
		"api.CacheSummary.npm":                           words(billetlease.BuildCacheOutcomes(), ""),
		"jobrecord.Cache.image":                          words(billetlease.ImageCaches(), ""),
		"jobrecord.Cache.actions":                        words(billetlease.ActionsCaches(), ""),
		"jobrecord.Cache.git":                            words(billetlease.BuildCacheOutcomes(), ""),
		"api.OutcomeCount.outcome":                       cacheOutcomes(),
		"api.EnergyFigure.source":                        words(billetlease.EnergySources(), "estimate"),
		"api.EnergySource.source":                        words(billetlease.EnergySources(), "estimate"),
		"jobrecord.PredictionJSON.level":                 words(alloc.RuntimeLevels()),
	} {
		if got := enums[member]; !slices.Equal(got, source) {
			t.Errorf("the API names %s as %v; its source's set is %v", member, got, source)
		}
	}

	// AND EVERY CLOSED MEMBER IS ONE: no answer's member the issue named is a plain string any longer.
	for _, member := range []string{"api.ErrorBody.code", "apiwire.SetupState.state", "apiwire.SetupState.reason",
		// Each answered by its source's own type (#2111), whose constants the document reads.
		"api.BrowserSessionResponse.state", "api.BrowserSessionResponse.release_reason",
		"api.BrowserContextRunResponse.state", "api.BrowserContextRunResponse.release_reason",
		"api.BrowserContextRunResponse.egress", "api.BrowserContextRunResponse.sign_in",
		"api.BrowserContextRunResponse.sign_in_reason", "api.BrowserContextRunResponse.egress_preference",
		"api.BrowserContextEgressResponse.state", "api.KeepAliveResponse.paused", "api.KeepAliveResponse.sign_in",
		"api.KeepAliveRunResponse.answer", "api.KeepAliveRunResponse.reason", "api.AuditRecordResponse.method",
		"api.BrowserContextResponse.status", "apiwire.RunResponse.suspension_detail", "api.StartLiveViewRequest.mode", "api.MintedLiveViewResponse.mode",
		"api.RevokedLiveViewResponse.mode", "api.SecretDeclaration.target", "api.SecretValueBody.encoding",
		"api.StatsBefore.state", "api.FleetHost.state", "api.FleetStore.state", "api.JobSummary.state",
		"api.StateCount.state", "api.CacheOutcomes.cache", "api.RepositoryCache.cache",
	} {
		if len(enums[member]) == 0 {
			t.Errorf("the API names no values for %s", member)
		}
	}
}

// AN ANSWER THAT COULD NOT BE ENCODED IS A 500 IN THE API'S OWN WORDS: the code internal, one of the closed set,
// which the document declares every route may answer.
func TestAnAnswerThatCouldNotBeEncodedIsA500(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	api.WriteJSON(rec, http.StatusOK, map[string]float64{"x": math.Inf(1)})

	var got api.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("the fallback is not an error body: %v: %s", err, rec.Body.Bytes())
	}
	if rec.Code != http.StatusInternalServerError || got.Error.Code != apiwire.CodeInternal {
		t.Errorf("answered %d %+v, want 500 %s", rec.Code, got.Error, apiwire.CodeInternal)
	}
	if !slices.Contains(documentEnums(t)["api.ErrorBody.code"], string(apiwire.CodeInternal)) {
		t.Error("the document does not name the code internal")
	}

	// EVERY ROUTE DECLARES IT, since any answer may be one that could not be encoded.
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}
	operations := 0
	for path, methods := range doc.Paths {
		for method, op := range methods {
			if op.Responses == nil {
				continue
			}
			operations++
			if _, ok := op.Responses["500"]; !ok {
				t.Errorf("%s %s declares no 500", method, path)
			}
		}
	}
	if operations == 0 {
		t.Error("the document holds no operation")
	}
}

// A KEY'S USE IS COUNTED BY THE METHODS HTTP DEFINES (#2111): the document's literals are net/http's own, and
// OTHER for any other.
func TestAKeysUseIsCountedByHTTPsMethods(t *testing.T) {
	t.Parallel()

	want := words([]string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions}, "OTHER")
	if got := documentEnums(t)["api.AuditRecordResponse.method"]; !slices.Equal(got, want) {
		t.Errorf("the API names a key's use's method as %v, want %v", got, want)
	}
}

// AN EVENT'S WORDS ARE OPEN BY DESIGN (#2111): a stored event is answered as it was told, a newer billet's
// type and data included, so the document names none of them as a closed set a reader could rely on.
func TestAnEventsWordsAreOpen(t *testing.T) {
	t.Parallel()

	enums := documentEnums(t)
	for _, member := range []string{"api.EventResponse.type", "api.EventData.mode", "api.EventData.state",
		"api.EventData.release_reason"} {
		if values := enums[member]; len(values) > 0 {
			t.Errorf("the API names %s as the closed set %v, though a newer billet's word is answered", member, values)
		}
	}
}

// settable is every permission mode a schedule may be saved in.
func settable() []schedule.PermissionMode {
	return slices.DeleteFunc(schedule.PermissionModes(), func(m schedule.PermissionMode) bool { return !m.Settable() })
}

// cacheOutcomes is every word any cache is recorded in, once each.
func cacheOutcomes() []string {
	all := append(append(words(billetlease.ImageCaches()), words(billetlease.ActionsCaches())...),
		words(billetlease.BuildCacheOutcomes())...)
	slices.Sort(all)

	return slices.Compact(all)
}
