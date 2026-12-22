package execution

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/diasYuri/y/pkg/tools"
)

type subagentDescriptorSpec struct {
	name                  string
	description           string
	schema                json.RawMessage
	historicalDescription string
	historicalSchema      json.RawMessage
}

const (
	historicalChildToolDescription = "Manage process-owned local child executions. Spawn returns an ID; list/wait shows durable results and approvals. Children share the workspace."
	historicalChildToolSchema      = `{"type":"object","properties":{"prompt":{"type":"string"},"name":{"type":"string"},"id":{"type":"string"},"task_id":{"type":"string"}},"additionalProperties":false}`
	preAlternativeGroupDescription = "Record a local execution decision or submit a complete, validated DAG of independently verifiable assignments with disjoint workspace-relative scopes. Conflict-free ready nodes start automatically up to capacity."
	preAlternativeGroupSchemaField = `,"alternative_group":{"type":"string","description":"Group read-only child assignments that search for alternative evidence for one result. Parent acceptance of the first verified delivery satisfies the group; other children are canceled and reconciled."}`
	preAlternativeGroupDependsNote = " A dependency on a member of an alternative group is released when any member is accepted."
)

var subagentDescriptorSpecs = map[string]subagentDescriptorSpec{
	"subagent_spawn": {
		name:                  "subagent_spawn",
		description:           "Start one ad hoc local child execution in the shared workspace and return its child ID. In planned delegation mode, the request is admitted through the delegation planner and scope queue (prefer subagent_plan for multi-node or scoped DAGs).",
		schema:                json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"Short descriptive name or objective label for the child assignment."},"prompt":{"type":"string","description":"Self-contained brief for the child, including concrete goal, relevant file/symbol references, constraints, and expected deliverable or checks."},"task_id":{"type":"string","description":"Optional durable task ID associated with this assignment."}},"required":["name","prompt"],"additionalProperties":false}`),
		historicalDescription: historicalChildToolDescription,
		historicalSchema:      json.RawMessage(historicalChildToolSchema),
	},
	"subagent_list": {
		name:                  "subagent_list",
		description:           "Inspect durable child executions, approvals, and current supervision state (plan revision, current attempts, valid next actions, no-progress diagnostics, and archived attempts). Call this before reviewing, retrying, taking over, or recovering after resume/compaction.",
		schema:                json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		historicalDescription: historicalChildToolDescription,
		historicalSchema:      json.RawMessage(historicalChildToolSchema),
	},
	"subagent_wait": {
		name:                  "subagent_wait",
		description:           "Wait for one child execution (when id is supplied) or all active children (when id is omitted) to settle, returning durable child status and outcome metadata.",
		schema:                json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Optional child run ID to wait on. Omit to wait until all active children settle."}},"additionalProperties":false}`),
		historicalDescription: historicalChildToolDescription,
		historicalSchema:      json.RawMessage(historicalChildToolSchema),
	},
	"subagent_cancel": {
		name:                  "subagent_cancel",
		description:           "Request cancellation of an active local child execution that is no longer needed.",
		schema:                json.RawMessage(`{"type":"object","properties":{"id":{"type":"string","description":"Child run ID to cancel."}},"required":["id"],"additionalProperties":false}`),
		historicalDescription: historicalChildToolDescription,
		historicalSchema:      json.RawMessage(historicalChildToolSchema),
	},
	"subagent_plan": {
		name:                  "subagent_plan",
		description:           "Record a local execution decision or submit a complete DAG of independently verifiable assignments with disjoint workspace-relative scopes. Use alternative_group for at least two read-only child searches with explicit read_scope, no write_scope, and matching task_id, optional status, and dependencies when one verified result satisfies the group. Conflict-free ready nodes start automatically up to capacity.",
		schema:                json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string","enum":["local","delegate"],"description":"Choose local for trivial or tightly sequential work, or delegate to schedule a DAG of assignments."},"reason":{"type":"string","description":"Concise justification for the local decision or delegation decomposition."},"nodes":{"type":"array","description":"Complete DAG of assignments when decision is delegate; preserve committed nodes and dependencies when revising.","items":{"type":"object","properties":{"id":{"type":"string","description":"Stable unique assignment node ID."},"task_id":{"type":"string","description":"Optional durable task or criterion ID (e.g. independent_review)."},"objective":{"type":"string","description":"Self-contained, synthesized brief stating concrete files, symbols, constraints, and goal."},"deliverable":{"type":"string","description":"Concrete, verifiable acceptance criteria and checks to return."},"owner":{"type":"string","enum":["parent","child"],"description":"Execution owner for this node."},"optional":{"type":"boolean","default":false,"description":"Whether the assignment may be abandoned with subagent_close if no longer needed."},"alternative_group":{"type":"string","description":"Group read-only child assignments that search for alternative evidence for one result. Parent acceptance of the first verified delivery satisfies the group; other children are canceled and reconciled."},"depends_on":{"type":"array","items":{"type":"string"},"description":"Node IDs that must be explicitly accepted before this node starts. A dependency on a member of an alternative group is released when any member is accepted."},"read_scope":{"type":"array","items":{"type":"string"},"description":"Workspace-relative file paths or directory prefixes the assignment may read."},"write_scope":{"type":"array","items":{"type":"string"},"description":"Disjoint workspace-relative paths the assignment may modify. Omit for read-only assignments."}},"required":["id","objective","deliverable","owner"],"additionalProperties":false}}},"required":["decision","reason"],"additionalProperties":false}`),
		historicalDescription: "Record a local decision or a complete, validated graph of independently deliverable assignments. Only conflict-free nodes are scheduled.",
		historicalSchema:      json.RawMessage(`{"type":"object","properties":{"decision":{"type":"string","enum":["local","delegate"]},"reason":{"type":"string"},"nodes":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"task_id":{"type":"string"},"objective":{"type":"string"},"deliverable":{"type":"string"},"owner":{"type":"string","enum":["parent","child"]},"optional":{"type":"boolean","default":false},"depends_on":{"type":"array","items":{"type":"string"}},"read_scope":{"type":"array","items":{"type":"string"}},"write_scope":{"type":"array","items":{"type":"string"}}},"required":["id","objective","deliverable","owner"],"additionalProperties":false}}},"required":["decision","reason"],"additionalProperties":false}`),
	},
	"subagent_takeover": {
		name:                  "subagent_takeover",
		description:           "Atomically assume ownership of a settled, blocked or rejected child-owned assignment as the parent while preserving its node_id and dependencies and archiving the prior attempt. Supply current revision and attempt from subagent_list; pending or uncertain durable effects block takeover.",
		schema:                json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string","description":"Stable assignment node ID from the current delegation plan."},"revision":{"type":"integer","minimum":1,"description":"Current delegation plan revision from subagent_list."},"attempt":{"type":"integer","minimum":0,"description":"Current attempt number of the assignment from subagent_list."}},"required":["node_id","revision","attempt"],"additionalProperties":false}`),
		historicalDescription: "Atomically take over a blocked or rejected assignment as its parent while preserving the assignment ID and archiving the prior attempt. Supply the current plan revision and attempt from supervision; pending or uncertain effects block takeover.",
		historicalSchema:      json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":0}},"required":["node_id","revision","attempt"],"additionalProperties":false}`),
	},
	"subagent_retry": {
		name:                  "subagent_retry",
		description:           "Request a bounded correction and launch one new child attempt for a rejected assignment while preserving its node_id and dependencies and archiving the prior attempt. Supply current revision and attempt from subagent_list; unresolved approvals or uncertain effects block retry.",
		schema:                json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string","description":"Stable assignment node ID of the rejected child assignment."},"revision":{"type":"integer","minimum":1,"description":"Current delegation plan revision from subagent_list."},"attempt":{"type":"integer","minimum":1,"description":"Current rejected attempt number from subagent_list."},"correction":{"type":"string","maxLength":4096,"description":"Concise, concrete correction instructions for the next attempt (max 4096 bytes)."}},"required":["node_id","revision","attempt","correction"],"additionalProperties":false}`),
		historicalDescription: "Request a bounded correction and start one new child run for the current rejected assignment attempt. Supply its current plan revision and attempt; unresolved or uncertain effects block retry.",
		historicalSchema:      json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":1},"correction":{"type":"string","maxLength":4096}},"required":["node_id","revision","attempt","correction"],"additionalProperties":false}`),
	},
	"subagent_close": {
		name:                  "subagent_close",
		description:           "Abandon an unaccepted optional assignment with an explicit reason without accepting it or canceling a running child. Dependents remain blocked until the plan is revised or each dependent is closed. Supply current revision and attempt from subagent_list.",
		schema:                json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string","description":"Stable assignment node ID of the optional assignment to abandon."},"revision":{"type":"integer","minimum":1,"description":"Current delegation plan revision from subagent_list."},"attempt":{"type":"integer","minimum":0,"description":"Current attempt number from subagent_list."},"reason":{"type":"string","description":"Explicit reason for abandoning the optional assignment."}},"required":["node_id","revision","attempt","reason"],"additionalProperties":false}`),
		historicalDescription: "Abandon an unaccepted optional assignment with an explicit reason. This does not accept the assignment or cancel a run; dependents remain blocked until the plan changes or they are closed. Supply the current plan revision and attempt from supervision.",
		historicalSchema:      json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"revision":{"type":"integer","minimum":1},"attempt":{"type":"integer","minimum":0},"reason":{"type":"string"}},"required":["node_id","revision","attempt","reason"],"additionalProperties":false}`),
	},
	"subagent_review": {
		name:                  "subagent_review",
		description:           "Explicitly accept a settled child delivery or completed parent-owned assignment with concrete evidence, or reject it with a reason. Acceptance is required to release dependent nodes.",
		schema:                json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string","description":"Stable assignment node ID being reviewed."},"attempt":{"type":"integer","minimum":1,"description":"Attempt number being reviewed. Defaults to 1."},"decision":{"type":"string","enum":["accept","reject"],"description":"Review verdict: accept verified complete work or reject incomplete/incorrect work."},"evidence":{"type":"string","description":"Concrete observed evidence tied to this attempt when accepting, or specific defect/reason when rejecting."}},"required":["node_id","decision","evidence"],"additionalProperties":false}`),
		historicalDescription: "Explicitly accept a settled child result or a completed parent-owned assignment with evidence, or reject it with a reason. Acceptance releases dependent work.",
		historicalSchema:      json.RawMessage(`{"type":"object","properties":{"node_id":{"type":"string"},"attempt":{"type":"integer","minimum":1,"description":"Child attempt being reviewed. Defaults to the first attempt."},"decision":{"type":"string","enum":["accept","reject"]},"evidence":{"type":"string"}},"required":["node_id","decision","evidence"],"additionalProperties":false}`),
	},
}

func subagentToolDescriptor(name string) tools.ToolDescriptor {
	spec := subagentDescriptorSpecs[name]
	return tools.ToolDescriptor{
		Name:        spec.name,
		Description: spec.description,
		InputSchema: append(json.RawMessage(nil), spec.schema...),
	}
}

func RestorePreAlternativeGroupDescriptors(descriptors []tools.ToolDescriptor) ([]tools.ToolDescriptor, bool) {
	historical := slices.Clone(descriptors)
	changed := false
	for i := range historical {
		if historical[i].Name != "subagent_plan" || historical[i].Description != subagentDescriptorSpecs["subagent_plan"].description || !bytes.Equal(historical[i].InputSchema, subagentDescriptorSpecs["subagent_plan"].schema) {
			continue
		}
		schema := strings.Replace(string(historical[i].InputSchema), preAlternativeGroupSchemaField, "", 1)
		if len(schema) == len(historical[i].InputSchema) {
			continue
		}
		schema = strings.Replace(schema, preAlternativeGroupDependsNote, "", 1)
		historical[i].Description = preAlternativeGroupDescription
		historical[i].InputSchema = json.RawMessage(schema)
		changed = true
	}
	return historical, changed
}

// RestorePreSubagentSchemasDescriptors returns a cloned descriptor slice with
// every upgraded subagent_* tool restored to its exact historical pre-schema-split
// description and JSON schema, preserving compatibility with prior checkpoints.
// Only descriptors matching the current upgraded specification are rewritten.
func RestorePreSubagentSchemasDescriptors(descriptors []tools.ToolDescriptor) ([]tools.ToolDescriptor, bool) {
	historical := slices.Clone(descriptors)
	changed := false
	for i := range historical {
		spec, ok := subagentDescriptorSpecs[historical[i].Name]
		if !ok {
			continue
		}
		if historical[i].Description != spec.description || !bytes.Equal(historical[i].InputSchema, spec.schema) {
			continue
		}
		historical[i].Description = spec.historicalDescription
		historical[i].InputSchema = append(json.RawMessage(nil), spec.historicalSchema...)
		changed = true
	}
	return historical, changed
}
