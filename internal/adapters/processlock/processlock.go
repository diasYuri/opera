// Package processlock provides process-death-aware file locks for adapters.
package processlock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// TryAcquire locks one named resource. The release function is safe to call
// once; the operating system releases the lock automatically when the process
// exits, including on an unclean crash.
func TryAcquire(ctx context.Context, root, key string) (func(), bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if key == "" {
		return nil, false, errors.New("process lock key is empty")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, false, err
	}
	sum := sha256.Sum256([]byte(key))
	path := filepath.Join(root, hex.EncodeToString(sum[:])+".lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	release, locked, err := lockFile(file)
	if err != nil || !locked {
		closeErr := file.Close()
		if err != nil {
			return nil, false, errors.Join(err, closeErr)
		}
		return nil, false, closeErr
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			release()
			_ = file.Close()
		})
	}, true, nil
}
