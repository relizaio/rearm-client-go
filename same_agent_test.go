package rearm

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Task TPF-392 (design TPF-390 3.4 and 3.7, test T-5340): the notice a barred agent reads and the coordinator
// seat's allowance past the same-agent rule.

const sameAgentAllowanceSelection = "fragment SameAgentAllowanceFields on AgentTaskSameAgentAllowance { role roleUuid" +
	" agent againstSignedOffAt grantedBy { ... ActorFields } grantedAt reason }"

// T-5340: the operations file holds both operations with the variables of 3.4 and 3.7.
func TestTheSameAgentOperations(t *testing.T) {
	for name, c := range map[string]struct {
		op   string
		want []string
	}{
		"notice": {AgentTasksBarredProgrammatic_Operation, []string{
			"query AgentTasksBarredProgrammatic", "$sessionUuid: ID!", "$boardUuid: ID", "$roles: [String!]",
			"agentTasksBarredProgrammatic(sessionUuid: $sessionUuid, boardUuid: $boardUuid, roles: $roles)",
		}},
		"allowance": {AgentTaskAllowSameAgentProgrammatic_Operation, []string{
			"mutation AgentTaskAllowSameAgentProgrammatic", "$taskUuid: ID!", "$sessionUuid: ID!", "$reason: String!",
			"agentTaskAllowSameAgentProgrammatic(taskUuid: $taskUuid, sessionUuid: $sessionUuid, reason: $reason)",
		}},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.op, w) {
				t.Errorf("%s lacks %q", name, w)
			}
		}
	}
	n := normalised(AgentTasksBarredProgrammatic_Operation)
	if !strings.Contains(n, "{ task key board role roleUuid reason lastSignOffRole lastSignOffAt queuedSince message }") {
		t.Errorf("the notice does not select every field of the entry: %s", n)
	}
	for _, field := range []string{"title", "agent", "session"} {
		if strings.Contains(n, " "+field+" ") {
			t.Errorf("the notice selects %s", field)
		}
	}
	a := normalised(AgentTaskAllowSameAgentProgrammatic_Operation)
	for _, w := range []string{sameAgentAllowanceSelection, "sameAgentAllowance { ... SameAgentAllowanceFields }",
		"statusHistory { from to at trigger actor { ... ActorFields } note }"} {
		if !strings.Contains(a, w) {
			t.Errorf("the allowance does not read back %q", w)
		}
	}
	if strings.Contains(AgentTaskAllowSameAgentProgrammatic_Operation, "$role") {
		t.Error("the allowance takes a role: the server derives it")
	}
}

// The schema copy carries what the CLI reads: the notice, the reasons, the trigger, and the three task fields the
// CLI completes task show with.
func TestTheSchemaCopyCarriesTheSameAgentTypes(t *testing.T) {
	if AgentStatusTriggerAllowSameAgent != "ALLOW_SAME_AGENT" {
		t.Error("the status trigger")
	}
	if AgentTaskBarReasonSameAgentAsLastSignoff != "SAME_AGENT_AS_LAST_SIGNOFF" {
		t.Error("the bar reason")
	}
	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	s := string(sdl)
	for _, w := range []string{"type AgentTaskBarredNotice {", "type AgentTaskNotTaken {", "type AgentTaskSameAgentAllowance {",
		"notTaken: AgentTaskNotTaken\n",
		"enum AgentTaskNotTakenReason {", "  SAME_AGENT_BARRED\n", "  NO_ACTIVE_SEAT\n", "sameAgentAllowance: AgentTaskSameAgentAllowance\n"} {
		if !strings.Contains(s, w) {
			t.Errorf("the schema copy lacks %q", w)
		}
	}
	if strings.Count(s, "sameAgentAllowance: AgentTaskSameAgentAllowance\n") != 2 {
		t.Error("sameAgentAllowance is not on both the task and the sign-off")
	}
}

// The generated types read the server's answers: a notice entry with its nulls, and the task the allowance returns.
func TestTheSameAgentAnswersUnmarshal(t *testing.T) {
	var notice AgentTasksBarredProgrammaticResponse
	body := `{"agentTasksBarredProgrammatic":[{"task":"t-1","key":"TPF-1","board":"b-1","role":"tester","roleUuid":null,` +
		`"reason":"SAME_AGENT_AS_LAST_SIGNOFF","lastSignOffRole":"tester","lastSignOffAt":"2026-12-11T23:46:00Z",` +
		`"queuedSince":"2026-12-12T14:01:14Z","message":"TPF-1 is queued for tester"}]}`
	if err := json.Unmarshal([]byte(body), &notice); err != nil {
		t.Fatal(err)
	}
	entries := notice.GetAgentTasksBarredProgrammatic()
	if len(entries) != 1 {
		t.Fatalf("entries %d", len(entries))
	}
	e := entries[0]
	if e.GetTask() != "t-1" || e.GetKey() == nil || *e.GetKey() != "TPF-1" || e.GetRoleUuid() != nil ||
		e.GetReason() != AgentTaskBarReasonSameAgentAsLastSignoff || e.GetMessage() != "TPF-1 is queued for tester" {
		t.Fatalf("entry %+v", e)
	}

	var allowed AgentTaskAllowSameAgentProgrammaticResponse
	body = `{"agentTaskAllowSameAgentProgrammatic":{"uuid":"t-1","key":"TPF-1","status":"QUEUED","role":"tester",` +
		`"sameAgentAllowance":{"role":"tester","roleUuid":"r-1","agent":"a-1","againstSignedOffAt":"2026-12-11T23:46:00Z",` +
		`"grantedBy":{"kind":"SESSION","uuid":"seat","name":null},"grantedAt":"2026-12-12T14:02:00Z","reason":"more tests"},` +
		`"statusHistory":[{"from":"QUEUED","to":"QUEUED","at":"2026-12-12T14:02:00Z","trigger":"ALLOW_SAME_AGENT",` +
		`"actor":{"kind":"SESSION","uuid":"seat","name":null},"note":"tester, same agent as the sign-off of 2026-12-11T23:46:00Z: more tests"}]}}`
	if err := json.Unmarshal([]byte(body), &allowed); err != nil {
		t.Fatal(err)
	}
	task := allowed.GetAgentTaskAllowSameAgentProgrammatic()
	al := task.GetSameAgentAllowance()
	if al == nil || al.GetAgent() == nil || *al.GetAgent() != "a-1" || al.GetReason() == nil || *al.GetReason() != "more tests" ||
		al.GetGrantedBy() == nil || al.GetGrantedBy().GetUuid() == nil || *al.GetGrantedBy().GetUuid() != "seat" {
		t.Fatalf("allowance %+v", al)
	}
	rows := task.GetStatusHistory()
	if len(rows) != 1 || rows[0].GetTrigger() == nil || *rows[0].GetTrigger() != AgentStatusTriggerAllowSameAgent {
		t.Fatalf("history %+v", rows)
	}
}
