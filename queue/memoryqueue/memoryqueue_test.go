package memoryqueue

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Martindeeepdark/go-common/queue"
)

func TestLeaseRecoveryAndReuse(t *testing.T) {
	d := New()
	now := time.Now()
	d.now = func() time.Time { return now }
	ctx := context.Background()
	reserve := func() queue.Reservation {
		r, err := d.Reserve(ctx, []string{"jobs"}, time.Millisecond)
		if err != nil || r == nil {
			t.Fatalf("missing reservation: %v", err)
		}
		return r
	}
	payload := []byte("value")
	if ok, err := d.Push(ctx, "jobs", "id", payload, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	payload[0] = 'x'
	first := reserve()
	if string(first.Payload()) != "value" {
		t.Fatal("push retained caller buffer")
	}
	first.Payload()[0] = 'y'
	now = now.Add(queue.Lease / 2)
	if ok, err := first.Renew(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	now = now.Add(queue.Lease / 2)
	if r, err := d.Reserve(ctx, []string{"jobs"}, time.Millisecond); err != nil || r != nil {
		t.Fatal("renew ignored", err)
	}
	now = now.Add(queue.Lease)
	second := reserve()
	if second.Attempts() != 2 || string(second.Payload()) != "value" {
		t.Fatal("incorrect redelivery")
	}
	if ok, err := first.Delete(ctx); err != nil || ok {
		t.Fatal("stale delete", err)
	}
	if ok, err := second.Delete(ctx); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := d.Push(ctx, "jobs", "id", payload, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if reserve().Attempts() != 1 {
		t.Fatal("attempts carried over")
	}
	if ok, err := first.Release(ctx, 0); err != nil || ok {
		t.Fatal("stale release", err)
	}
}

func TestWakeupAndExclusiveReservation(t *testing.T) {
	d := New()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	const n = 12
	results := make(chan queue.JobID, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := d.Reserve(ctx, []string{"other", "jobs"}, time.Second)
			if err != nil || r == nil {
				t.Errorf("reserve: %v", err)
				return
			}
			results <- r.ID()
		}()
	}
	for i := 0; i < n; i++ {
		if ok, err := d.Push(ctx, "jobs", queue.NewID(), nil, time.Millisecond); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	wg.Wait()
	close(results)
	seen := map[queue.JobID]bool{}
	for id := range results {
		if seen[id] {
			t.Fatal("double reservation")
		}
		seen[id] = true
	}
}
