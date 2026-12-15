package core

import (
	"context"
	"fmt"
	"slices"

	"github.com/diasYuri/y/pkg/component"
	yruntime "github.com/diasYuri/y/pkg/runtime"
)

type compositionBuilder struct {
	profile       runtimeProfile
	registrations []ComponentRegistration
	input         ComponentBuildInput
}

func (b compositionBuilder) build() (*CompositionPlan, error) {
	definitions := make([]component.Definition, 0, len(b.registrations))
	for _, registration := range b.registrations {
		definition, err := registration.Build(b.input)
		if err != nil {
			return nil, fmt.Errorf("build component %q: %w", registration.ID, err)
		}
		if definition.Descriptor.ID != string(registration.ID) {
			return nil, fmt.Errorf("component %q built descriptor for %q", registration.ID, definition.Descriptor.ID)
		}
		if len(definition.Descriptor.Capabilities) == 0 {
			return nil, fmt.Errorf("component %q must declare its capabilities in the Y descriptor", registration.ID)
		}
		definitions = append(definitions, definition)
	}
	// Graph conflicts, service bindings, versions and topological order are Y's.
	harness, err := yruntime.NewHarness(definitions...)
	if err != nil {
		return nil, err
	}
	descriptors := harness.Descriptors()
	service := component.Reference(b.input.keys.service)
	if !slices.ContainsFunc(descriptors, func(d component.Descriptor) bool {
		return slices.Contains(d.Provides, service) && slices.ContainsFunc(d.Capabilities, func(c component.Capability) bool {
			return c.ID == b.profile.capability
		})
	}) {
		return nil, fmt.Errorf("execution service %q must declare capability %q", service.ID, b.profile.capability)
	}
	return &CompositionPlan{
		ProfileID: b.profile.id, keys: b.input.keys, harness: harness,
		Summary: summarizeComposition(b.profile.id, descriptors, b.registrations, b.input),
	}, nil
}

func componentDefinition(id, capability string, provides, requires []component.ServiceRef, start func(context.Context, *component.Scope) error) component.Definition {
	descriptor := component.Descriptor{
		ID: id, Version: "1.0.0", Provides: provides, Requires: requires,
		Capabilities: []component.Capability{{ID: capability}},
	}
	return component.Define(descriptor, func() (component.Component, error) {
		return component.ComponentFunc(start), nil
	})
}
