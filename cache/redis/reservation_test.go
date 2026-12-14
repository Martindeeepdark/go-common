package redis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

func testReservation(t *testing.T) (*Client, StockReservation) {
	t.Helper()
	addr := os.Getenv("STOCK_TEST_REDIS_ADDR")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	}
	c := New(addr)
	prefix := fmt.Sprintf("test:{%d-%d}:", os.Getpid(), time.Now().UnixNano())
	r := StockReservation{prefix + "stock", prefix + "reserved", prefix + "limit", prefix + "metadata", "order-A", 1}
	ctx := context.Background()
	t.Cleanup(func() {
		if err := c.Redis().Del(ctx, r.StockKey, r.ReservedKey, r.PurchaseKey, r.MetadataKey).Err(); err != nil {
			t.Error(err)
		}
		_ = c.Close()
	})
	if err := c.Redis().Set(ctx, r.StockKey, 10, 0).Err(); err != nil {
		t.Fatal(err)
	}
	return c, r
}

func TestReservationLifecycle(t *testing.T) {
	c, r := testReservation(t)
	ctx := context.Background()
	check := func(want ReservationResult) func(ReservationResult, error) {
		return func(got ReservationResult, err error) {
			t.Helper()
			if err != nil || got != want {
				t.Fatalf("result=%d err=%v want=%d", got, err, want)
			}
		}
	}
	check(ReservationChanged)(c.ReserveWithLimit(ctx, r, 1, time.Hour))
	check(ReservationUnchanged)(c.ReserveWithLimit(ctx, r, 1, time.Hour))
	other := r
	other.OrderNo = "order-B"
	check(ReservationLimitExceeded)(c.ReserveWithLimit(ctx, other, 1, time.Hour))
	other.Quantity = 11
	check(ReservationOutOfStock)(c.ReserveWithLimit(ctx, other, 0, 0))
	other.Quantity = 1
	check(ReservationChanged)(c.ReserveWithLimit(ctx, other, 0, 0))
	check(ReservationChanged)(c.ReleaseReservation(ctx, other))
	if used, err := c.Redis().Get(ctx, r.PurchaseKey).Int64(); err != nil || used != 1 {
		t.Fatalf("unlimited order affected counter: %v %v", used, err)
	}
	for _, bad := range []StockReservation{
		{r.StockKey, r.ReservedKey, r.PurchaseKey + "x", r.MetadataKey, r.OrderNo, 1},
		{r.StockKey, r.ReservedKey, r.PurchaseKey, r.MetadataKey, r.OrderNo, 2},
	} {
		if _, err := c.ReleaseReservation(ctx, bad); !errors.Is(err, ErrReservationMismatch) {
			t.Fatalf("unexpected mismatch error: %v", err)
		}
	}
	check(ReservationChanged)(c.ReleaseReservation(ctx, r))
	check(ReservationUnchanged)(c.ReleaseReservation(ctx, r))
	check(ReservationClosed)(c.ReserveWithLimit(ctx, r, 1, time.Hour))
	if stock, err := c.Redis().Get(ctx, r.StockKey).Int64(); err != nil || stock != 10 {
		t.Fatalf("stock=%d err=%v", stock, err)
	}
	if n, err := c.Redis().Exists(ctx, r.PurchaseKey, r.ReservedKey).Result(); err != nil || n != 0 {
		t.Fatalf("remaining counter/set: %v %v", n, err)
	}
}

func TestReservationFailureLeavesStockAlone(t *testing.T) {
	c, r := testReservation(t)
	ctx := context.Background()
	for _, n := range []int64{-1, 0, 1 << 53} {
		bad := r
		bad.Quantity = n
		if _, err := c.ReserveWithLimit(ctx, bad, 2, 0); err == nil {
			t.Fatalf("accepted quantity %d", n)
		}
	}
	if err := c.Redis().Set(ctx, r.PurchaseKey, "bad", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReserveWithLimit(ctx, r, 2, 0); err == nil {
		t.Fatal("accepted corrupt counter")
	}
	if v, err := c.Redis().Get(ctx, r.StockKey).Int64(); err != nil || v != 10 {
		t.Fatalf("stock=%v err=%v", v, err)
	}
	if err := c.Redis().Del(ctx, r.StockKey, r.PurchaseKey).Err(); err != nil {
		t.Fatal(err)
	}
	if got, err := c.ReserveWithLimit(ctx, r, 2, 0); err != nil || got != ReservationStockMissing {
		t.Fatalf("missing stock: %d %v", got, err)
	}
}

func TestReservationRace(t *testing.T) {
	c, r := testReservation(t)
	ctx := context.Background()
	for _, release := range []bool{false, true} {
		var wg sync.WaitGroup
		var changed atomic.Int32
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var got ReservationResult
				var err error
				if release {
					got, err = c.ReleaseReservation(ctx, r)
				} else {
					got, err = c.ReserveWithLimit(ctx, r, 32, time.Hour)
				}
				if err != nil {
					t.Error(err)
					return
				}
				if got == ReservationChanged {
					changed.Add(1)
				} else if got != ReservationUnchanged {
					t.Errorf("unexpected replay result=%v", got)
				}
			}()
		}
		wg.Wait()
		if changed.Load() != 1 {
			t.Fatalf("mutations=%d", changed.Load())
		}
		stock, err := c.Redis().Get(ctx, r.StockKey).Int64()
		if err != nil {
			t.Fatal(err)
		}
		used, err := c.Redis().Get(ctx, r.PurchaseKey).Int64()
		if release {
			if n, e := c.Redis().Exists(ctx, r.PurchaseKey).Result(); e != nil || n != 0 || stock != 10 {
				t.Fatalf("after release stock=%d used=%d (%v)", stock, used, e)
			}
		} else if err != nil || used != 1 || stock != 9 {
			t.Fatalf("after reserve stock=%d used=%d (%v)", stock, used, err)
		}
		t.Logf("32 calls, release=%t, inventory changes=%d, stock=%d, quota=%d", release, changed.Load(), stock, used)
	}
}
