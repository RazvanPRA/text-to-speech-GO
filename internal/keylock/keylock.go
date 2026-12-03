// Package keylock serializes work on the same cache key inside the server:
// audiostore.Put (write file, then index) and purge eviction (delete row,
// then file) take the key's lock, so eviction never removes a file that was
// just re-written. A nil *Locks is valid and locks nothing.
package keylock

import "sync"

const stripes = 256

// Locks is a fixed set of mutexes selected by the key's first byte.
type Locks struct{ mu [stripes]sync.Mutex }

// New returns a lock set.
func New() *Locks { return &Locks{} }

// Lock locks key and returns its unlock function.
func (l *Locks) Lock(key [32]byte) func() {
	if l == nil {
		return func() {}
	}
	m := &l.mu[key[0]]
	m.Lock()
	return m.Unlock
}
