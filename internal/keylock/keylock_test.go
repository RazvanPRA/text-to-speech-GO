package keylock

import (
	"sync"
	"testing"
)

func TestSameKeyIsExclusive(t *testing.T) {
	l := New()
	var k [32]byte
	n, peak, cur := 0, 0, 0
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			unlock := l.Lock(k)
			mu.Lock()
			cur++
			peak = max(peak, cur)
			mu.Unlock()
			n++ // guarded by the key lock
			mu.Lock()
			cur--
			mu.Unlock()
			unlock()
		})
	}
	wg.Wait()
	if n != 50 || peak != 1 {
		t.Fatalf("n %d peak %d", n, peak)
	}
	var nilLocks *Locks
	nilLocks.Lock(k)() // no-op
}
