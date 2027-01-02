package rearm

import (
	"context"
	"net/http"
	"testing"
)

// T-3409: the CPROP-6 input fields of BranchesSpecInput reach the wire only when set, so a NAME-pattern
// apply sends the bytes it sent before the schema refresh, which servers without CPROP-6 accept.
func TestApplyBranchesWireFormCPROP34(t *testing.T) {
	scope := DependencyPatternScopeAll
	target := DependencyPatternTargetProperty
	pattern := "^lib-.*$"

	cases := []struct {
		name   string
		branch *BranchSpecInput
		want   string
	}{
		{
			name: "name-pattern",
			branch: &BranchSpecInput{
				Name:               "main",
				DependencyPatterns: []*DependencyPatternSpecInput{{Pattern: &pattern}},
			},
			want: `{"spec":{"kind":"BRANCHES","version":1,"component":"c-1","authoritative":null,"branches":[{"name":"main","type":null,"versionSchema":null,"marketingVersionSchema":null,"vcsBranch":null,"autoIntegrate":null,"findingAnalyticsParticipation":null,"dependencyPatterns":[{"pattern":"^lib-.*$","targetBranchName":null,"defaultStatus":null,"fallbackToBase":null}]}]},"dryRun":true}`,
		},
		{
			name: "property-pattern",
			branch: &BranchSpecInput{
				Name:                   "main",
				DependencyPatternScope: &scope,
				DependencyPatterns: []*DependencyPatternSpecInput{{
					MatchTarget:        &target,
					PropertyConditions: []*PropertyConditionInput{{Key: "team", Values: []string{"payments"}}},
					AcceptedSources:    []PropertySource{PropertySourceOrgSync},
				}},
			},
			want: `{"spec":{"kind":"BRANCHES","version":1,"component":"c-1","authoritative":null,"branches":[{"name":"main","type":null,"versionSchema":null,"marketingVersionSchema":null,"vcsBranch":null,"autoIntegrate":null,"findingAnalyticsParticipation":null,"dependencyPatterns":[{"pattern":null,"targetBranchName":null,"defaultStatus":null,"fallbackToBase":null,"matchTarget":"PROPERTY","propertyConditions":[{"key":"team","values":["payments"]}],"acceptedSources":["ORG_SYNC"]}],"dependencyPatternScope":"ALL"}]},"dryRun":true}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newBatchRecorder(t, batchReply{status: http.StatusOK, body: `{"data":{"applyBranchesProgrammatic":null}}`})
			spec := &BranchesSpecInput{
				Kind:      DeclarativeKindBranches,
				Version:   1,
				Component: "c-1",
				Branches:  []*BranchSpecInput{tc.branch},
			}
			dryRun := true
			if _, err := ApplyBranches(context.Background(), srv.client(t), spec, &dryRun, nil); err != nil {
				t.Fatal(err)
			}
			if len(srv.variables) != 1 {
				t.Fatalf("requests = %d, want 1", len(srv.variables))
			}
			if got := string(srv.variables[0]); got != tc.want {
				t.Errorf("variables =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}
