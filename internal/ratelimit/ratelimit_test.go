package ratelimit

import (
	"fmt"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestBurstThenRefill(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(2, 3, c.now) // 2 tokens/s, burst 3
	for i := range 3 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("request %d refused", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait != 500*time.Millisecond {
		t.Fatalf("over burst: ok=%v wait=%v", ok, wait)
	}
	// Other keys have their own bucket.
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("other key refused")
	}
	c.advance(500 * time.Millisecond)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("not refilled")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("refilled too much")
	}
	// Never more than the burst, however long it waits.
	c.advance(time.Hour)
	n := 0
	for {
		if ok, _ := l.Allow("a"); !ok {
			break
		}
		n++
	}
	if n != 3 {
		t.Fatalf("after idle: %d allowed, want 3", n)
	}
}

func TestMapIsCapped(t *testing.T) {
	c := &clock{t: time.Unix(1000, 0)}
	l := New(1, 2, c.now)
	for i := range MaxKeys + 100 {
		l.Allow(fmt.Sprint(i))
		l.Allow(fmt.Sprint(i)) // empty each bucket so none is "full again"
	}
	if l.Len() > MaxKeys {
		t.Fatalf("%d buckets", l.Len())
	}
	// Once buckets refill they are dropped first.
	c.advance(time.Minute)
	l.Allow("new")
	if l.Len() != 1 {
		t.Fatalf("full buckets not evicted: %d", l.Len())
	}
}
