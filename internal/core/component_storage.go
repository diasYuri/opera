package core

import (
	"context"
	"errors"
	"path/filepath"

	operasqlite "github.com/diasYuri/opera/internal/adapters/persistence/sqlite"
	"github.com/diasYuri/opera/internal/modules/execution"
	"github.com/diasYuri/y/pkg/component"
	"github.com/diasYuri/y/pkg/storage/sqlite"
)

var _ execution.ContextArchiveStore = (*operasqlite.Store)(nil)

func storageDefinition(keys compositionKeys, data, workspace string, inspection bool) component.Definition {
	return componentDefinition("storage", "durable-storage", []component.ServiceRef{component.Reference(keys.store), component.Reference(keys.records)}, nil, func(ctx context.Context, scope *component.Scope) error {
		path := filepath.Join(data, "opera.db")
		var store execution.ExecutionStore
		var closeStore func() error
		if inspection {
			readOnly, openErr := operasqlite.OpenExecutionReadOnly(ctx, path)
			if openErr != nil {
				return openErr
			}
			store, closeStore = readOnly, readOnly.Close
		} else {
			writable, openErr := sqlite.Open(ctx, path)
			if openErr != nil {
				return openErr
			}
			store, closeStore = writable, writable.Close
		}
		if err := scope.Track(func(context.Context) error { return closeStore() }); err != nil {
			return errors.Join(err, closeStore())
		}
		var records execution.Records
		var closeRecords func() error
		if inspection {
			readOnly, openErr := operasqlite.OpenReadOnly(ctx, path, workspace)
			if openErr != nil {
				return openErr
			}
			records, closeRecords = readOnly, readOnly.Close
		} else {
			writable, openErr := operasqlite.Open(ctx, path, workspace)
			if openErr != nil {
				return openErr
			}
			records, closeRecords = writable, writable.Close
		}
		if err := scope.Track(func(context.Context) error { return closeRecords() }); err != nil {
			return errors.Join(err, closeRecords())
		}
		if err := component.Provide(scope, keys.records, records); err != nil {
			return err
		}
		return component.Provide(scope, keys.store, store)
	})
}
