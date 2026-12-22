package execution

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/diasYuri/y/pkg/tools"
)

func registerSubagentToolsForTest(t *testing.T, registry *tools.Registry) {
	t.Helper()
	work := NewWork(nil, 2, 1)
	if err := work.registerChildTools(registry); err != nil {
		t.Fatal(err)
	}
	if err := work.registerDelegationTools(registry); err != nil {
		t.Fatal(err)
	}
}

func TestSubagentToolDescriptorsHaveDedicatedSchemasAndDescriptions(t *testing.T) {
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(t.Context()) }()
	registerSubagentToolsForTest(t, registry)

	type schemaShape struct {
		Type                 string                     `json:"type"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Required             []string                   `json:"required"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}

	expectations := map[string]struct {
		props    []string
		required []string
	}{
		"subagent_spawn":    {props: []string{"name", "prompt", "task_id"}, required: []string{"name", "prompt"}},
		"subagent_list":     {props: nil, required: nil},
		"subagent_wait":     {props: []string{"id"}, required: nil},
		"subagent_cancel":   {props: []string{"id"}, required: []string{"id"}},
		"subagent_plan":     {props: []string{"decision", "reason", "nodes"}, required: []string{"decision", "reason"}},
		"subagent_takeover": {props: []string{"node_id", "revision", "attempt"}, required: []string{"node_id", "revision", "attempt"}},
		"subagent_retry":    {props: []string{"node_id", "revision", "attempt", "correction"}, required: []string{"node_id", "revision", "attempt", "correction"}},
		"subagent_close":    {props: []string{"node_id", "revision", "attempt", "reason"}, required: []string{"node_id", "revision", "attempt", "reason"}},
		"subagent_review":   {props: []string{"node_id", "attempt", "decision", "evidence"}, required: []string{"node_id", "decision", "evidence"}},
	}

	seenDescriptions := map[string]string{}
	for name, want := range expectations {
		desc, _, ok := registry.Get(name)
		if !ok {
			t.Fatalf("tool %q not registered", name)
		}
		if desc.Description == "" {
			t.Fatalf("tool %q has empty description", name)
		}
		if other, dup := seenDescriptions[desc.Description]; dup {
			t.Errorf("tools %q and %q share identical description %q", other, name, desc.Description)
		}
		seenDescriptions[desc.Description] = name

		var parsed schemaShape
		if err := json.Unmarshal(desc.InputSchema, &parsed); err != nil {
			t.Fatalf("tool %q schema is invalid JSON: %v", name, err)
		}
		if parsed.Type != "object" {
			t.Errorf("tool %q schema type = %q, want object", name, parsed.Type)
		}
		if parsed.AdditionalProperties == nil || *parsed.AdditionalProperties {
			t.Errorf("tool %q schema must set additionalProperties=false", name)
		}
		var gotProps []string
		for k := range parsed.Properties {
			gotProps = append(gotProps, k)
		}
		slices.Sort(gotProps)
		wantProps := slices.Clone(want.props)
		slices.Sort(wantProps)
		if !slices.Equal(gotProps, wantProps) {
			t.Errorf("tool %q properties = %v, want %v", name, gotProps, wantProps)
		}
		if !slices.Equal(parsed.Required, want.required) {
			t.Errorf("tool %q required = %v, want %v", name, parsed.Required, want.required)
		}
	}
}

func TestAlternativeGroupSchemaPreservesHistoricalPlanCheckpoints(t *testing.T) {
	spec := subagentDescriptorSpecs["subagent_plan"]
	var current struct {
		Properties map[string]struct {
			Items struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(spec.schema, &current); err != nil {
		t.Fatal(err)
	}
	nodes, ok := current.Properties["nodes"]
	if !ok {
		t.Fatal("current plan schema is missing nodes")
	}
	if _, ok := nodes.Items.Properties["alternative_group"]; !ok {
		t.Fatal("current plan schema does not expose alternative_group")
	}

	var historical struct {
		Properties map[string]struct {
			Items struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(spec.historicalSchema, &historical); err != nil {
		t.Fatal(err)
	}
	oldNodes := historical.Properties["nodes"]
	if _, ok := oldNodes.Items.Properties["alternative_group"]; ok {
		t.Fatal("historical checkpoint schema was changed by alternative groups")
	}
}

func TestRestorePreSubagentSchemasDescriptors(t *testing.T) {
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(t.Context()) }()
	registerSubagentToolsForTest(t, registry)

	current := registry.List()
	restored, changed := RestorePreSubagentSchemasDescriptors(current)
	if !changed {
		t.Fatal("expected RestorePreSubagentSchemasDescriptors to rewrite upgraded subagent_* descriptors")
	}
	for _, desc := range restored {
		spec, ok := subagentDescriptorSpecs[desc.Name]
		if !ok {
			continue
		}
		if desc.Description != spec.historicalDescription {
			t.Errorf("tool %q restored description mismatch", desc.Name)
		}
		if string(desc.InputSchema) != string(spec.historicalSchema) {
			t.Errorf("tool %q restored schema mismatch", desc.Name)
		}
	}

	// Synthetic / unrelated descriptors must remain untouched.
	synthetic := []tools.ToolDescriptor{
		{Name: "subagent_plan", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	out, changed := RestorePreSubagentSchemasDescriptors(synthetic)
	if changed {
		t.Fatal("expected synthetic descriptors not to be rewritten")
	}
	if string(out[0].InputSchema) != `{"type":"object"}` {
		t.Fatalf("synthetic descriptor mutated: %s", out[0].InputSchema)
	}
}

func TestRestorePreAlternativeGroupDescriptors(t *testing.T) {
	registry := tools.NewRegistry()
	defer func() { _ = registry.Close(t.Context()) }()
	registerSubagentToolsForTest(t, registry)

	current := registry.List()
	restored, changed := RestorePreAlternativeGroupDescriptors(current)
	if !changed {
		t.Fatal("expected the alternative group field to restore the prior plan descriptor")
	}
	var found bool
	for i := range restored {
		if restored[i].Name != "subagent_plan" {
			continue
		}
		found = true
		if restored[i].Description != preAlternativeGroupDescription {
			t.Fatalf("restored plan description = %q", restored[i].Description)
		}
		var schema struct {
			Properties map[string]struct {
				Items struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(restored[i].InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		if _, ok := schema.Properties["nodes"].Items.Properties["alternative_group"]; ok {
			t.Fatal("restored plan schema still exposes alternative_group")
		}
		if string(restored[i].InputSchema) == string(current[i].InputSchema) {
			t.Fatal("restored plan schema did not change")
		}
	}
	if !found {
		t.Fatal("subagent_plan descriptor was not registered")
	}

	unchanged, changed := RestorePreAlternativeGroupDescriptors(restored)
	if changed {
		t.Fatal("restoring an already historical descriptor should be a no-op")
	}
	if !slices.EqualFunc(unchanged, restored, func(a, b tools.ToolDescriptor) bool {
		return a.Name == b.Name && a.Description == b.Description && string(a.InputSchema) == string(b.InputSchema)
	}) {
		t.Fatal("historical descriptors changed during a no-op restore")
	}
}
