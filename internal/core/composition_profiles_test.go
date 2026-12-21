package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/component"
	"github.com/diasYuri/y/pkg/providers"
	"github.com/diasYuri/y/pkg/providers/providertest"
	yruntime "github.com/diasYuri/y/pkg/runtime"
	"github.com/diasYuri/y/pkg/tools"
)

func TestDefaultCompositionContracts(t *testing.T) {
	// Captured before the composition refactor. The descriptors include service
	// contracts, capabilities, component versions and the start order from Y.
	const executionGraph = "e3f7658ab09634857a0160aef3c3c093df13c0a545e757e5b951136073c3fe99"
	for _, tc := range []struct {
		profile ProfileID
		graph   string
	}{
		{ProfileDefault, executionGraph},
		{ProfileHeadless, executionGraph},
		{ProfileInspection, "98c59320b01f5f2a8db37ac35d606108778da70f9163a77a5e942e3e9af46761"},
	} {
		t.Run(string(tc.profile), func(t *testing.T) {
			cfg := compositionConfig(t)
			opts := Options{Profile: tc.profile, Offline: true, ProviderFactory: func(context.Context, config.Resolved) (providers.Provider, error) {
				return providertest.NewFakeProvider(), nil
			}}
			plan, err := ResolveComposition(cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(plan.harness.Descriptors())
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != tc.graph {
				t.Fatalf("graph contract digest = %s; descriptors = %s", got, raw)
			}
			if tc.profile == ProfileInspection {
				return
			}
			r, err := Open(t.Context(), cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := r.Close(t.Context()); err != nil {
					t.Error(err)
				}
			}()
			if got := r.Extensions.ToolGeneration(); got != "48f35a017f1ca33ddf20591bd4482a03a159f476b4ed46b6eb31e0b128ed3cb8" {
				t.Errorf("default tool generation = %s", got)
			}
			if got := r.Extensions.PreSubagentSchemasGeneration(); got != "5cec33a219bed194586e11cb8e70d0baf4e4667c5747023f04b9c1f1c92d4eec" {
				t.Errorf("pre-subagent-schemas tool generation = %s", got)
			}
			if got := r.Extensions.PreGitReadGeneration(); got != "7a0dfbbc34247c25c34387c22ff60ef4a4a65b9bafdcc2321a1faf43b7e667fa" {
				t.Errorf("pre-git-read tool generation = %s", got)
			}
			if got := r.Extensions.PreTakeoverGeneration(); got != "26ea0ffb0543cb83fa5774719f2d8f1d0a3d5f94a6149f759d78e593f5b4be8b" {
				t.Errorf("pre-takeover tool generation = %s", got)
			}
			if got := r.Extensions.PreContextReadGeneration(); got != "73867a81692a6d5d56a4338c959e4ab976785584d2d86a6bbfda153f2ef0b52a" {
				t.Errorf("pre-context-read tool generation = %s", got)
			}
			view, err := r.Extensions.AcquireRuntimeView(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			currentTools := view.Tools().List()
			if err := view.Close(); err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(currentTools, func(tool tools.ToolDescriptor) bool { return execution.IsWorkContractTool(tool.Name) }) {
				t.Fatal("ordinary runtime view exposes work contract tools")
			}
			for _, historical := range []struct {
				name                      string
				removed                   map[string]bool
				stripGitRead              bool
				historicalPlan            bool
				historicalSubagentSchemas bool
				wantHash                  string
			}{
				{name: "pre-subagent-schemas", historicalSubagentSchemas: true, wantHash: "5cec33a219bed194586e11cb8e70d0baf4e4667c5747023f04b9c1f1c92d4eec"},
				{name: "pre-git-read", stripGitRead: true, historicalSubagentSchemas: true, wantHash: "7a0dfbbc34247c25c34387c22ff60ef4a4a65b9bafdcc2321a1faf43b7e667fa"},
				{name: "pre-takeover", removed: map[string]bool{"subagent_takeover": true, "subagent_retry": true, "subagent_close": true}, stripGitRead: true, historicalPlan: true, historicalSubagentSchemas: true, wantHash: "26ea0ffb0543cb83fa5774719f2d8f1d0a3d5f94a6149f759d78e593f5b4be8b"},
				{name: "pre-context-read", removed: map[string]bool{"subagent_takeover": true, "subagent_retry": true, "subagent_close": true, execution.SessionContextReadToolName: true}, stripGitRead: true, historicalPlan: true, historicalSubagentSchemas: true, wantHash: "73867a81692a6d5d56a4338c959e4ab976785584d2d86a6bbfda153f2ef0b52a"},
				{name: "pre-close", removed: map[string]bool{"subagent_close": true}, stripGitRead: true, historicalPlan: true, historicalSubagentSchemas: true, wantHash: "c27f37def10f104b5867befe4b61ccc6583c2afd3cb98eb6ad59f832953b1667"},
			} {
				priorTools := slices.Clone(currentTools)
				if historical.historicalSubagentSchemas {
					priorTools, _ = execution.RestorePreSubagentSchemasDescriptors(priorTools)
				}
				priorTools = slices.DeleteFunc(priorTools, func(tool tools.ToolDescriptor) bool {
					return historical.removed[tool.Name] || (historical.stripGitRead && execution.IsGitReadTool(tool.Name))
				})
				if historical.historicalPlan {
					for i := range priorTools {
						if priorTools[i].Name == "subagent_plan" {
							priorTools[i].InputSchema = json.RawMessage(historicalSubagentPlanSchema)
						}
					}
				}
				for name := range historical.removed {
					if slices.ContainsFunc(priorTools, func(tool tools.ToolDescriptor) bool { return tool.Name == name }) {
						t.Fatalf("%s registry still contains %s", historical.name, name)
					}
				}
				raw, err := json.Marshal(priorTools)
				if err != nil {
					t.Fatal(err)
				}
				got := fmt.Sprintf("%x", sha256.Sum256(append(raw, []byte(r.Extensions.Digest())...)))
				if got != historical.wantHash {
					t.Errorf("%s historical composition generation = %s, want %s", historical.name, got, historical.wantHash)
				}
			}
			if got := r.Extensions.PreDelegationGeneration(); got != "398165de3f2d4bfd53bd5746e44eb145257ca1adb85bb504a91d8e481b459ab0" {
				t.Errorf("pre-delegation tool generation = %s", got)
			}
			if got := r.Extensions.LegacyToolGeneration(); got != "6923cf05042eda457d056710190191f2863bbf701bffbc9d92c9e7b7ec65526c" {
				t.Errorf("legacy tool generation = %s", got)
			}
		})
	}
}

func TestInspectionCompositionDoesNotCreateSQLiteDatabase(t *testing.T) {
	cfg := compositionConfig(t)
	path := filepath.Join(cfg.Paths.Data, "opera.db")
	runtime, err := Open(t.Context(), cfg, Options{Profile: ProfileInspection, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := runtime.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("inspection composition created SQLite database: %v", err)
	}
}

func TestOptionalCompiledComponentIsExplicitAndDiagnosticDoesNotActivateIt(t *testing.T) {
	cfg := compositionConfig(t)
	const id ComponentID = "fixture-observation"
	key := component.NewKey[string]("fixture.observation", "2.0.0")
	marker := filepath.Join(cfg.Paths.Workspace, "started")
	var constructed, closed int
	catalog, err := DefaultComponentCatalog(ComponentRegistration{
		ID: id, ConfigKeys: []string{"policy"},
		Build: func(input ComponentBuildInput) (component.Definition, error) {
			settingsKey := input.keys.settings
			descriptor := component.Descriptor{
				ID: string(id), Version: "1.0.0",
				Provides:     []component.ServiceRef{component.Reference(key)},
				Requires:     []component.ServiceRef{component.Reference(settingsKey)},
				Capabilities: []component.Capability{{ID: "observe"}},
			}
			return component.Define(descriptor, func() (component.Component, error) {
				constructed++
				return component.ComponentFunc(func(_ context.Context, scope *component.Scope) error {
					settings, err := component.Require(scope, settingsKey)
					if err != nil {
						return err
					}
					if err := os.WriteFile(marker, nil, 0600); err != nil {
						return err
					}
					if err := scope.Track(func(context.Context) error { closed++; return nil }); err != nil {
						return err
					}
					return component.Provide(scope, key, settings.cfg.String("policy"))
				}), nil
			}), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Profile: ProfileInspection, Catalog: catalog}
	base, err := DescribeComposition(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(base.Components, func(c SelectedComponent) bool { return c.ID == string(id) }) {
		t.Fatal("registration changed the default profile")
	}
	opts.IncludeComponents = []ComponentID{id}
	summary, err := DescribeComposition(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := ResolveComposition(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary, plan.Summary) {
		t.Fatalf("diagnostic and startup graphs differ: %+v / %+v", summary, plan.Summary)
	}
	if i := slices.IndexFunc(summary.Components, func(c SelectedComponent) bool { return c.ID == string(id) }); i < 0 ||
		!slices.Equal(summary.Components[i].Provides, []component.ServiceRef{component.Reference(key)}) ||
		!slices.Equal(summary.Components[i].Config, []ConfigProvenance{{Key: "policy", Source: "flag"}}) {
		t.Fatalf("optional service or provenance missing from diagnostic: %+v", summary.Components)
	}
	for _, path := range []string{cfg.Paths.Data, marker} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("diagnostic or graph resolution touched %q: %v", path, err)
		}
	}
	if constructed != 0 {
		t.Fatalf("diagnostic or graph resolution invoked the Y factory %d times", constructed)
	}
	r, err := Open(t.Context(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if got, err := yruntime.Resolve(r.Harness, key); err != nil || got != "ask" {
		t.Fatalf("optional service = %q, %v", got, err)
	}
	for range 2 {
		if err := r.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if constructed != 1 || closed != 1 {
		t.Fatalf("component factory and close calls = %d, %d", constructed, closed)
	}
}

func TestOptionalCompiledComponentRejectsInvalidSelectionsBeforeActivation(t *testing.T) {
	cfg := compositionConfig(t)
	const id ComponentID = "fixture-invalid"
	var constructed bool
	catalog, err := DefaultComponentCatalog(ComponentRegistration{
		ID: id,
		Build: func(ComponentBuildInput) (component.Definition, error) {
			return component.Define(component.Descriptor{
				ID: string(id), Version: "1.0.0",
				Requires:     []component.ServiceRef{{ID: "fixture.missing", Version: "1.0.0"}},
				Capabilities: []component.Capability{{ID: "observe"}},
			}, func() (component.Component, error) {
				constructed = true
				return component.ComponentFunc(func(context.Context, *component.Scope) error { return nil }), nil
			}), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   ComponentID
		want string
	}{
		{id, "fixture.missing"},
		{"fixture-unknown", "is not registered"},
		{"storage", "belongs to slot"},
		{"inspection", "duplicate"},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			opts := Options{Profile: ProfileInspection, Catalog: catalog, IncludeComponents: []ComponentID{tc.id}}
			if _, err := DescribeComposition(cfg, opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("describe error = %v, want %q", err, tc.want)
			}
			if r, err := Open(t.Context(), cfg, opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				if r != nil {
					_ = r.Close(t.Context())
				}
				t.Fatalf("open error = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(cfg.Paths.Data); constructed || !os.IsNotExist(err) {
				t.Fatalf("invalid graph started a component: constructed = %t, stat = %v", constructed, err)
			}
		})
	}
}
