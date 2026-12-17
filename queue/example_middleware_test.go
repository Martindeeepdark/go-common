package queue_test

import (
	"context"
	"fmt"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Martindeeepdark/go-common/queue"
	"github.com/Martindeeepdark/go-common/queue/redisqueue"
)

type invoiceJob struct{ InvoiceID int }

func (j invoiceJob) Handle(context.Context) error {
	fmt.Println("handle invoice", j.InvoiceID)
	return nil
}

// This example runs a producer and a worker against an isolated Redis emulator.
func ExampleQueue_Use() {
	server, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	defer server.Close()
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer func() { _ = rdb.Close() }()
	q, err := queue.New(redisqueue.New(rdb, "example"), invoiceJob{})
	if err != nil {
		panic(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()

	q.Use(queue.Observe(func(_ context.Context, info queue.Info, _ time.Duration, err error) {
		fmt.Printf("observed queue=%s attempt=%d err=%v\n", info.Queue, info.Attempt, err)
		if info.Attempt > 0 {
			stop()
		} // Stop the example after one execution.
	}))
	q.UseDispatch(func(ctx context.Context, next queue.Next) error {
		fmt.Println("before dispatch")
		return next(ctx)
	})
	q.UseHandle(func(ctx context.Context, next queue.Next) error {
		fmt.Println("before handle")
		err := next(ctx)
		fmt.Println("after handle")
		return err
	})

	if _, err := q.Dispatch(ctx, invoiceJob{InvoiceID: 42}); err != nil {
		panic(err)
	}
	if err := q.Worker("default").Run(ctx); err != nil {
		panic(err)
	}

	// Output:
	// before dispatch
	// observed queue=default attempt=0 err=<nil>
	// before handle
	// handle invoice 42
	// after handle
	// observed queue=default attempt=1 err=<nil>
}
