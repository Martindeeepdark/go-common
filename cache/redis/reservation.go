package redis

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

//go:embed scripts/reservation.lua
var reservationSource string
var reservationScript = goredis.NewScript(reservationSource)

// StockReservation names one order. The stock, active order set, per-user
// counter and metadata hash must be distinct keys on the same Redis node.
// An order number is unique within a SKU. Keep metadata until activity cleanup.
type StockReservation struct {
	StockKey, ReservedKey, PurchaseKey, MetadataKey string
	OrderNo                                         string
	Quantity                                        int64
}

type ReservationResult int64

const (
	ReservationChanged       ReservationResult = 1
	ReservationUnchanged     ReservationResult = 2
	ReservationOutOfStock    ReservationResult = 3
	ReservationLimitExceeded ReservationResult = 4
	ReservationClosed        ReservationResult = 5
	ReservationStockMissing  ReservationResult = 6
)

var ErrReservationMismatch = errors.New("stock reservation identity or quantity mismatch")

// ReserveWithLimit applies the counter and the reservation together. A zero
// limit disables counting. A zero TTL keeps the counter until explicit cleanup.
func (c *Client) ReserveWithLimit(ctx context.Context, r StockReservation, limit int64, ttl time.Duration) (ReservationResult, error) {
	return c.changeReservation(ctx, r, "reserve", limit, ttl)
}

// ReleaseReservation refunds the original counter once. A missing active
// reservation is a no-op; an active one with missing stock is an error.
func (c *Client) ReleaseReservation(ctx context.Context, r StockReservation) (ReservationResult, error) {
	return c.changeReservation(ctx, r, "release", 0, 0)
}

func (c *Client) changeReservation(ctx context.Context, r StockReservation, op string, limit int64, ttl time.Duration) (ReservationResult, error) {
	const maxExact = (1 << 53) - 1
	if r.OrderNo == "" || r.Quantity <= 0 || r.Quantity > maxExact || limit < 0 || limit > maxExact || ttl < 0 || (ttl > 0 && ttl < time.Millisecond) {
		return 0, errors.New("invalid stock reservation arguments")
	}
	keys := []string{r.StockKey, r.ReservedKey, r.PurchaseKey, r.MetadataKey}
	for i, k := range keys {
		if k == "" {
			return 0, errors.New("empty reservation key")
		}
		for _, other := range keys[:i] {
			if k == other {
				return 0, errors.New("reservation keys must be distinct")
			}
		}
	}
	n, err := reservationScript.Run(ctx, c.rdb, keys, op, r.OrderNo, r.Quantity, limit, ttl.Milliseconds()).Int64()
	if err != nil {
		return 0, fmt.Errorf("stock %s: %w", op, err)
	}
	if n == -1 {
		return 0, ErrReservationMismatch
	}
	if n < 1 || n > int64(ReservationStockMissing) {
		return 0, fmt.Errorf("stock %s: unexpected code %d", op, n)
	}
	return ReservationResult(n), nil
}
