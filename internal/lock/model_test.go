package lock_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/hachibu/dibs/internal/lock"
)

const modelTTL = 60

const (
	outHeld    = "held"
	outNotHeld = "not-held"
)

// cell is the reference model of one lock key: who holds it and whether the
// lease has run out. An empty owner means the key is free.
type cell struct {
	owner   string
	expired bool
}

func (c cell) free() bool { return c.owner == "" || c.expired }

func liveLock(owner string) lock.Lock {
	return lock.Lock{Owner: owner, AcquiredAt: time.Now(), TTLSeconds: modelTTL}
}

// staleLock is a lease that ran out long ago, with no sleeping or clock.
func staleLock(owner string) lock.Lock {
	return lock.Lock{Owner: owner, AcquiredAt: time.Now().Add(-time.Hour), TTLSeconds: modelTTL}
}

func isHeld(err error) bool {
	var he *lock.HeldError

	return errors.As(err, &he)
}

// outcome names an engine result so it can be compared with the model's.
func outcome(err error) string {
	var fe *lock.FullError

	switch {
	case err == nil:
		return "ok"
	case isHeld(err), errors.As(err, &fe):
		return outHeld
	case errors.Is(err, lock.ErrNotHeld):
		return outNotHeld
	default:
		return "error: " + err.Error()
	}
}

func expect(t *rapid.T, op, got, want string) {
	t.Helper()

	if got != want {
		t.Fatalf("%s: engine says %q, model says %q", op, got, want)
	}
}

func pick(t *rapid.T) string {
	return rapid.SampledFrom([]string{"ann", "bob", "cy", "dee"}).Draw(t, "owner")
}

// mutexModel drives one mutex key and its reference model side by side.
type mutexModel struct {
	st lock.Store
	m  cell
}

func (x *mutexModel) acquire(stale bool) func(*rapid.T) {
	return func(t *rapid.T) {
		o := pick(t)
		l := liveLock(o)

		if stale {
			l = staleLock(o)
		}

		_, err := x.st.TryAcquire(context.Background(), l)

		want := outHeld
		if x.m.free() { // a released or expired key can be taken by anyone
			want, x.m = "ok", cell{owner: o, expired: stale}
		}

		expect(t, "acquire "+o, outcome(err), want)
	}
}

func (x *mutexModel) release(t *rapid.T) {
	o := pick(t)
	_, err := x.st.Release(context.Background(), o, false)

	want := "ok"

	switch {
	case x.m.owner == "":
		want = outNotHeld
	case x.m.owner != o:
		want = outHeld // only the holder can release without force
	default:
		x.m = cell{}
	}

	expect(t, "release "+o, outcome(err), want)
}

func (x *mutexModel) forceRelease(t *rapid.T) {
	_, err := x.st.Release(context.Background(), pick(t), true)

	want := "ok"
	if x.m.owner == "" {
		want = outNotHeld
	}

	x.m = cell{}

	expect(t, "force-release", outcome(err), want)
}

func (x *mutexModel) renew(t *rapid.T) {
	o := pick(t)
	_, err := x.st.Renew(context.Background(), o, 0, false)

	want := "ok"

	switch {
	case x.m.owner == "":
		want = outNotHeld
	case x.m.owner != o:
		want = outHeld // only the holder can renew without force
	default:
		x.m.expired = false
	}

	expect(t, "renew "+o, outcome(err), want)
}

// expire backdates the current lease: swap it for one that ran out long ago.
func (x *mutexModel) expire(t *rapid.T) {
	if x.m.owner == "" {
		return
	}

	ctx := context.Background()

	if _, err := x.st.Release(ctx, x.m.owner, true); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := x.st.TryAcquire(ctx, staleLock(x.m.owner)); err != nil {
		t.Fatalf("expire: %v", err)
	}

	x.m.expired = true
}

// check compares Get with the model; there is never more than one holder.
func (x *mutexModel) check(t *rapid.T) {
	l, _, err := x.st.Get(context.Background())
	if x.m.owner == "" {
		if !errors.Is(err, lock.ErrNotHeld) {
			t.Fatalf("key should be free, got %v", err)
		}

		return
	}

	if err != nil || l.Owner != x.m.owner || l.Expired() != x.m.expired {
		t.Fatalf("Get = %+v, %v; model holds %+v", l, err, x.m)
	}
}

func TestModelMutex(t *testing.T) {
	base := newStore(t, "model")
	keys := 0 // a fresh key per run

	rapid.Check(t, func(t *rapid.T) {
		keys++
		x := &mutexModel{st: base.At(fmt.Sprint("mutex-", keys))}

		t.Repeat(map[string]func(*rapid.T){
			"acquire":       x.acquire(false),
			"acquire-stale": x.acquire(true),
			"release":       x.release,
			"force-release": x.forceRelease,
			"renew":         x.renew,
			"expire":        x.expire,
			"":              x.check,
		})
	})
}

// semModel drives a semaphore and its per-slot reference model.
type semModel struct {
	sem   lock.Semaphore
	slots []cell
}

// find is the lowest slot owner holds, the way the engine looks it up.
func (x *semModel) find(o string) int {
	for i, c := range x.slots {
		if c.owner == o {
			return i
		}
	}

	return -1
}

func (x *semModel) acquire(stale bool) func(*rapid.T) {
	return func(t *rapid.T) {
		o := pick(t)
		l := liveLock(o)

		if stale {
			l = staleLock(o)
		}

		free := 0

		for _, c := range x.slots {
			if c.free() {
				free++
			}
		}

		n, _, err := x.sem.TryAcquire(context.Background(), l)

		want := outHeld
		if free > 0 {
			want = "ok"
		}

		expect(t, "acquire "+o, outcome(err), want)

		if err != nil {
			return
		}

		if n < 0 || n >= len(x.slots) || !x.slots[n].free() {
			t.Fatalf("acquire %s: engine gave slot %d, model has %+v", o, n, x.slots)
		}

		x.slots[n] = cell{owner: o, expired: stale}
	}
}

func (x *semModel) release(t *rapid.T) {
	o := pick(t)
	n, err := x.sem.Release(context.Background(), o, false)

	want := "ok"

	if i := x.find(o); i < 0 {
		want = outNotHeld
	} else {
		x.slots[i] = cell{}
	}

	expect(t, "release "+o, outcome(err), want)

	if err == nil && n != 1 {
		t.Fatalf("release freed %d slots", n)
	}
}

func (x *semModel) forceRelease(t *rapid.T) {
	n, err := x.sem.Release(context.Background(), pick(t), true)
	if err != nil {
		t.Fatal(err)
	}

	want := 0

	for i, c := range x.slots {
		if c.owner != "" {
			want++
		}

		x.slots[i] = cell{}
	}

	if n != want {
		t.Fatalf("force-release freed %d slots, model says %d", n, want)
	}
}

func (x *semModel) renew(t *rapid.T) {
	o := pick(t)
	n, _, err := x.sem.Renew(context.Background(), o, 0)

	want := "ok"

	if i := x.find(o); i < 0 {
		want = outNotHeld
	} else {
		x.slots[i].expired = false

		if err == nil && n != i {
			t.Fatalf("renewed slot %d, model says %d", n, i)
		}
	}

	expect(t, "renew "+o, outcome(err), want)
}

func (x *semModel) expire(t *rapid.T) {
	i := rapid.IntRange(0, len(x.slots)-1).Draw(t, "slot")
	if x.slots[i].owner == "" {
		return
	}

	ctx, o := context.Background(), x.slots[i].owner

	if _, err := x.sem.Slot(i).Release(ctx, o, true); err != nil {
		t.Fatal(err)
	}

	if _, err := x.sem.Slot(i).TryAcquire(ctx, staleLock(o)); err != nil {
		t.Fatal(err)
	}

	x.slots[i].expired = true
}

// check compares Held with the model and counts the live holders.
func (x *semModel) check(t *rapid.T) {
	held, err := x.sem.Held(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	live := 0

	for i, c := range x.slots {
		l, ok := held[i]
		if ok != (c.owner != "") || (ok && (l.Owner != c.owner || l.Expired() != c.expired)) {
			t.Fatalf("slot %d: engine %+v (%v), model %+v", i, l, ok, c)
		}

		if ok && !l.Expired() {
			live++
		}
	}

	if live > len(x.slots) { // never more live holders than slots
		t.Fatalf("%d live holders in a semaphore of %d", live, len(x.slots))
	}
}

func TestModelSemaphore(t *testing.T) {
	base := newStore(t, "model")
	keys := 0 // a fresh key per run

	rapid.Check(t, func(t *rapid.T) {
		keys++
		size := rapid.IntRange(1, 3).Draw(t, "size")
		x := &semModel{
			sem:   lock.NewSemaphore(base.At(fmt.Sprint("sem-", keys)), size),
			slots: make([]cell, size),
		}

		t.Repeat(map[string]func(*rapid.T){
			"acquire":       x.acquire(false),
			"acquire-stale": x.acquire(true),
			"release":       x.release,
			"force-release": x.forceRelease,
			"renew":         x.renew,
			"expire":        x.expire,
			"":              x.check,
		})
	})
}
