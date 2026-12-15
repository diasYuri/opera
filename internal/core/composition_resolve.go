package core

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/diasYuri/opera/internal/modules/configuration"
	yruntime "github.com/diasYuri/y/pkg/runtime"
)

type CompositionPlan struct {
	ProfileID ProfileID
	Summary   CompositionSummary
	keys      compositionKeys
	harness   *yruntime.Harness
}

// ResolveComposition builds and validates a graph without opening resources.
func ResolveComposition(cfg config.Resolved, opts Options) (*CompositionPlan, error) {
	return resolveComposition(cfg, opts, false)
}

func resolveComposition(cfg config.Resolved, opts Options, allowUnconfigured bool) (*CompositionPlan, error) {
	profile, err := selectRuntimeProfile(opts)
	if err != nil {
		return nil, err
	}
	plan, err := resolveProfileComposition(profile, cfg, opts, allowUnconfigured)
	if err != nil {
		return nil, fmt.Errorf("composition profile %q: %w", profile.id, err)
	}
	return plan, nil
}

func resolveProfileComposition(profile runtimeProfile, cfg config.Resolved, opts Options, allowUnconfigured bool) (*CompositionPlan, error) {
	opts, err := normalizeCompositionOptions(profile.id, opts)
	if err != nil {
		return nil, err
	}
	input, err := resolveComponentInputs(cloneConfig(cfg), opts, allowUnconfigured)
	if err != nil {
		return nil, err
	}
	catalog := opts.Catalog
	if catalog == nil {
		catalog, err = DefaultComponentCatalog()
		if err != nil {
			return nil, err
		}
	}
	registrations, err := catalog.selectRegistrations(profile.components)
	if err != nil {
		return nil, err
	}
	return compositionBuilder{profile: profile, registrations: registrations, input: input}.build()
}

func normalizeCompositionOptions(profile ProfileID, opts Options) (Options, error) {
	opts.Profile = profile
	opts.Selections = maps.Clone(opts.Selections)
	opts.IncludeComponents = slices.Clone(opts.IncludeComponents)
	opts.ToolPacks = slices.Clone(opts.ToolPacks)
	opts.DisabledToolPacks = slices.Clone(opts.DisabledToolPacks)
	opts.ContextPaths = slices.Clone(opts.ContextPaths)
	if opts.ResponseFormat != nil {
		format := *opts.ResponseFormat
		format.Schema = slices.Clone(format.Schema)
		opts.ResponseFormat = &format
	}
	if err := validateResponseFormat(opts.ResponseFormat); err != nil {
		return Options{}, err
	}
	switch opts.Thinking {
	case "", "off", "minimal", "low", "medium", "high", "xhigh", "max":
	default:
		return Options{}, errors.New("unsupported thinking level")
	}

	return opts, nil
}

func resolveComponentInputs(cfg config.Resolved, opts Options, allowUnconfigured bool) (ComponentBuildInput, error) {
	input := ComponentBuildInput{Config: cfg, options: opts, keys: newCompositionKeys()}
	if opts.Profile == ProfileInspection {
		return input, nil
	}
	var err error
	if opts.ProviderCatalog == nil {
		input.options.ProviderCatalog, err = DefaultCatalog(cfg.CustomProviders...)
		if err != nil {
			return ComponentBuildInput{}, err
		}
	}
	input.packs, err = selectToolPacks(opts.ToolPacks, opts.DisabledToolPacks)
	if err != nil {
		return ComponentBuildInput{}, err
	}
	if opts.ResumeID == "" {
		input.search, err = resolveExecutionSearch(cfg, input.options, allowUnconfigured)
		if err != nil {
			return ComponentBuildInput{}, err
		}
	}
	return input, nil
}

// Resume resolves model and search only after startup-settings restores the
// checkpoint inputs. A diagnostic can describe the graph before onboarding.
func resolveExecutionSearch(cfg config.Resolved, opts Options, allowUnconfigured bool) (searchSelection, error) {
	if err := validateExecutionSelection(cfg, opts, allowUnconfigured); err != nil {
		return searchSelection{}, err
	}
	selected, err := selectSearch(cfg, opts)
	if err != nil {
		return searchSelection{}, err
	}
	if !allowUnconfigured {
		if err := selected.checkInputs(opts); err != nil {
			return searchSelection{}, err
		}
	}
	return selected, nil
}

func validateExecutionSelection(cfg config.Resolved, opts Options, allowUnconfigured bool) error {
	if opts.Management {
		return nil
	}
	id := cfg.String("provider")
	if id != "" && opts.ProviderFactory == nil && !opts.ProviderCatalog.Has(id) {
		return fmt.Errorf("provider %q is not registered", id)
	}
	if !allowUnconfigured && (id == "" || cfg.String("model") == "") {
		return errors.New("choose a provider and model before execution; use opera onboarding or --provider/--model")
	}
	return nil
}

func (p *CompositionPlan) runtime() (*Runtime, error) {
	service, err := yruntime.Resolve(p.harness, p.keys.service)
	if err != nil {
		return nil, err
	}
	settings, err := yruntime.Resolve(p.harness, p.keys.settings)
	if err != nil {
		return nil, err
	}
	result := &Runtime{Harness: p.harness, Service: service, cfg: settings.cfg, opts: settings.opts}
	if p.ProfileID != ProfileInspection {
		result.Extensions, err = yruntime.Resolve(p.harness, p.keys.extensions)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}
