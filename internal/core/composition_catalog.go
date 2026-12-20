package core

import (
	"fmt"
	"regexp"
	"slices"

	"github.com/diasYuri/opera/internal/modules/configuration"
	"github.com/diasYuri/y/pkg/component"
)

type ComponentID string
type ComponentSlot string

const StorageSlot ComponentSlot = "storage"

type ComponentBuildInput struct {
	Config  config.Resolved
	options Options
	keys    compositionKeys
	packs   []ToolPack
	search  searchSelection
}

type ComponentRegistration struct {
	ID         ComponentID
	Slot       ComponentSlot
	ConfigKeys []string
	// Build describes the component during resolution and doctor. Acquire resources only in Start.
	Build func(ComponentBuildInput) (component.Definition, error)
}

type ComponentCatalog struct {
	entries map[ComponentID]ComponentRegistration
}

var compositionID = regexp.MustCompile(`^[a-z][a-z0-9._-]*$`)

func NewComponentCatalog(registrations ...ComponentRegistration) (*ComponentCatalog, error) {
	entries := make(map[ComponentID]ComponentRegistration, len(registrations))
	fields := make(map[string]bool)
	for _, field := range config.Schema() {
		fields[field.Key] = true
	}
	for _, registration := range registrations {
		if !compositionID.MatchString(string(registration.ID)) || registration.Build == nil {
			return nil, fmt.Errorf("component %q requires a valid ID and definition builder", registration.ID)
		}
		if registration.Slot != "" && registration.Slot != StorageSlot {
			return nil, fmt.Errorf("component %q declares unknown slot %q", registration.ID, registration.Slot)
		}
		if _, exists := entries[registration.ID]; exists {
			return nil, fmt.Errorf("duplicate component %q", registration.ID)
		}
		for _, key := range registration.ConfigKeys {
			if !fields[key] {
				return nil, fmt.Errorf("component %q references unknown configuration key %q; declare it in the configuration schema", registration.ID, key)
			}
		}
		registration.ConfigKeys = slices.Clone(registration.ConfigKeys)
		entries[registration.ID] = registration
	}
	return &ComponentCatalog{entries: entries}, nil
}

func (c *ComponentCatalog) selectRegistrations(selections []componentSelection) ([]ComponentRegistration, error) {
	registrations := make([]ComponentRegistration, 0, len(selections))
	for _, selection := range selections {
		registration, ok := c.entries[selection.id]
		if !ok {
			return nil, fmt.Errorf("component %q is not registered", selection.id)
		}
		if registration.Slot != selection.slot {
			return nil, fmt.Errorf("component %q belongs to slot %q, cannot use in slot %q", selection.id, registration.Slot, selection.slot)
		}
		registrations = append(registrations, registration)
	}
	return registrations, nil
}

func DefaultComponentCatalog(additional ...ComponentRegistration) (*ComponentCatalog, error) {
	entry := func(id ComponentID, slot ComponentSlot, build func(ComponentBuildInput) component.Definition, keys ...string) ComponentRegistration {
		return ComponentRegistration{ID: id, Slot: slot, ConfigKeys: keys, Build: func(input ComponentBuildInput) (component.Definition, error) {
			return build(input), nil
		}}
	}
	withKeys := func(build func(compositionKeys) component.Definition) func(ComponentBuildInput) component.Definition {
		return func(input ComponentBuildInput) component.Definition { return build(input.keys) }
	}
	return NewComponentCatalog(append([]ComponentRegistration{
		entry("storage", StorageSlot, func(input ComponentBuildInput) component.Definition {
			return storageDefinition(input.keys, input.Config.Paths.Data, input.Config.Paths.Workspace, input.options.Profile == ProfileInspection)
		}),
		entry("startup-settings", "", func(input ComponentBuildInput) component.Definition {
			return settingsDefinition(input.keys, startupSettings{cfg: input.Config, opts: input.options, search: input.search})
		}, "provider", "model", "thinking"),
		entry("execution-state", "", withKeys(executionStateDefinition), "policy", "agents.max_concurrent", "agents.max_depth", "limits.worker_tokens"),
		entry("provider", "", withKeys(providerDefinition), "provider", "model", "base_url", "credential_ref", "accounting.prices_file"),
		entry("tools", "", func(input ComponentBuildInput) component.Definition {
			return toolsDefinition(input.keys, input.packs)
		}, "policy", "limits.process_timeout", "limits.output_bytes", "extensions.file", "search.provider"),
		entry("runner", "", withKeys(runnerDefinition), "thinking", "limits.process_timeout", "limits.context_tokens", "limits.attachment_bytes"),
		entry("application", "", withKeys(applicationDefinition), "limits.context_tokens", "limits.attachment_bytes"),
		entry("inspection", "", withKeys(inspectionDefinition), "provider", "model", "policy", "agents.max_concurrent", "agents.max_depth", "limits.worker_tokens"),
	}, additional...)...)
}
