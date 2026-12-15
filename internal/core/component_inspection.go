package core

import (
	"context"

	"github.com/diasYuri/y/pkg/component"
)

func inspectionDefinition(keys compositionKeys) component.Definition {
	return componentDefinition("inspection", "inspect-records", []component.ServiceRef{component.Reference(keys.service)}, []component.ServiceRef{component.Reference(keys.settings), component.Reference(keys.store), component.Reference(keys.records)}, func(_ context.Context, scope *component.Scope) error {
		service, _, err := baseExecutionService(keys, scope)
		if err != nil {
			return err
		}
		if err := scope.Track(service.Close); err != nil {
			return err
		}
		return component.Provide(scope, keys.service, service)
	})
}
