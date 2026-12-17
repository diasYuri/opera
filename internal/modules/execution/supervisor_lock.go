package execution

import "context"

// childProcessLocker is implemented by persistence adapters that can prove a
// previous owner process has exited. A missing capability permits first-time
// admission but never recovery of a persisted running claim.
type childProcessLocker interface {
	TryChildProcessLock(context.Context, string) (release func(), acquired bool, err error)
}

func (w *Work) tryChildProcessLock(ctx context.Context, id string) (release func(), acquired bool, err error) {
	locker, ok := w.Store.(childProcessLocker)
	if !ok {
		return func() {}, false, nil
	}
	return locker.TryChildProcessLock(ctx, id)
}

func (w *Work) hasChildProcessLocker() bool {
	_, ok := w.Store.(childProcessLocker)
	return ok
}
