package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store keeps current snapshots, state indexes and a capped audit log.
// Use one prefix per environment and a single Redis primary for WATCH/MULTI.
type Store struct {
	client    *redis.Client
	prefix    string
	retention time.Duration
}

func NewStore(c *redis.Client, prefix string, retention time.Duration) *Store {
	if retention <= 0 {
		retention = 24 * time.Hour
	}
	return &Store{c, prefix + ":", retention}
}

var errNoChange = errors.New("unchanged")

func (s *Store) key(id string) string      { return s.prefix + "run:" + id }
func (s *Store) index(state string) string { return s.prefix + "index:" + state }
func (s *Store) Get(ctx context.Context, id string) (Record, error) {
	var r Record
	raw, err := s.client.Get(ctx, s.key(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return r, ErrMissing
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(raw, &r)
	return r, err
}

// change does not retry callbacks. A competing worker must redeliver.
func (s *Store) change(ctx context.Context, id string, mutate func(*Record) error) (r Record, err error) {
	key := s.key(id)
	err = s.client.Watch(ctx, func(tx *redis.Tx) error {
		raw, e := tx.Get(ctx, key).Bytes()
		if e != nil && !errors.Is(e, redis.Nil) {
			return e
		}
		if e == nil {
			if e = json.Unmarshal(raw, &r); e != nil {
				return e
			}
		}
		old := r.State
		if e = mutate(&r); errors.Is(e, errNoChange) {
			return nil
		} else if e != nil {
			return e
		}
		now := time.Now().UTC()
		r.UpdatedAt = now
		r.Revision++
		raw, e = json.Marshal(r)
		if e != nil {
			return e
		}
		// Active entries must survive long delays and backoffs.
		expiry := now.Add(s.retention)
		if !r.terminal() {
			for _, t := range []time.Time{r.DueAt, r.Next} {
				if t.After(now) {
					expiry = maxTime(expiry, t.Add(s.retention))
				}
			}
		}
		_, e = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Set(ctx, key, raw, expiry.Sub(now))
			if old != "" && old != r.State {
				p.ZRem(ctx, s.index(old), id)
			}
			for _, state := range []string{"all", r.State} {
				idx := s.index(state)
				p.ZAdd(ctx, idx, redis.Z{Member: id, Score: float64(expiry.UnixMilli())})
				p.ZRemRangeByScore(ctx, idx, "-inf", strconv.FormatInt(now.UnixMilli(), 10))
			}
			if r.State == Failed || r.State == Succeeded || r.State == Skipped {
				p.LPush(ctx, s.prefix+"recent", raw)
				p.LTrim(ctx, s.prefix+"recent", 0, 499)
				p.Expire(ctx, s.prefix+"recent", s.retention)
			}
			return nil
		})
		return e
	}, key)
	if errors.Is(err, redis.TxFailedErr) {
		err = ErrConflict
	}
	return r, err
}
func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Published may run after a fast consumer. Never overwrite an existing attempt.
func (s *Store) Published(ctx context.Context, r Record, publishErr error) error {
	r.ID = ID(r.Name, r.Ref)
	_, err := s.change(ctx, r.ID, func(cur *Record) error {
		if cur.ID != "" {
			return errNoChange
		}
		*cur = r
		cur.CreatedAt = time.Now()
		cur.State = Pending
		cur.Next = r.DueAt
		if publishErr != nil {
			cur.State = Failed
			cur.CanRetry = true
			cur.Error = shortError(publishErr)
			cur.Next = time.Time{}
		}
		return nil
	})
	return err
}

// Retry serializes manual retries. A crashed publisher leaves a recoverable
// pending lease. The callback must republish the stored reference, never arbitrary input.
func (s *Store) Retry(ctx context.Context, id, queue, actor string, publish func(context.Context, Record) error) error {
	if publish == nil || actor == "" {
		return ErrConflict
	}
	if paused, err := s.Paused(ctx, queue); err != nil {
		return err
	} else if paused {
		return ErrPaused
	}
	claimed, err := s.change(ctx, id, func(r *Record) error {
		if r.ID == "" {
			return ErrMissing
		}
		if r.Queue != queue || !r.CanRetry || !(r.State == Failed || r.State == Pending && time.Now().After(r.Next)) {
			return ErrConflict
		}
		r.State = Pending
		r.Attempt = 0
		r.Replays++
		r.Next = time.Now().Add(15 * time.Second)
		r.Worker = actor
		return nil
	})
	if err != nil {
		return err
	}
	send, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err = s.audit(ctx, actor, "retry", id)
	if err == nil {
		err = publish(send, claimed)
	}
	finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	_, saveErr := s.change(finish, id, func(r *Record) error {
		if r.Revision != claimed.Revision {
			return ErrConflict
		}
		r.Next = time.Time{}
		r.Error = ""
		r.CanRetry = false
		if err != nil {
			r.State = Failed
			r.Error = shortError(err)
			r.CanRetry = true
		}
		return nil
	})
	return errors.Join(err, saveErr)
}
func (s *Store) Paused(ctx context.Context, queue string) (bool, error) {
	n, err := s.client.Exists(ctx, s.prefix+"pause:"+queue).Result()
	return n > 0, err
}
func (s *Store) SetPaused(ctx context.Context, queue, actor string, paused bool) error {
	key := s.prefix + "pause:" + queue
	action := "resume"
	if paused {
		action = "pause"
	}
	if err := s.audit(ctx, actor, action, queue); err != nil {
		return err
	}
	if paused {
		return s.client.Set(ctx, key, actor, 0).Err()
	}
	return s.client.Del(ctx, key).Err()
}
func (s *Store) audit(ctx context.Context, actor, action, target string) error {
	key := s.prefix + "audit"
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.LPush(ctx, key, fmt.Sprintf("%s %s %s %s", time.Now().UTC().Format(time.RFC3339), actor, action, target))
		p.LTrim(ctx, key, 0, 499)
		return nil
	})
	return err
}

// Observe schedules low-rate jobs without gating their execution on Redis health.
func (s *Store) Observe(ctx context.Context, r Record, interval time.Duration) error {
	r.ID = ID("schedule:"+r.Name, r.Worker+"/"+strconv.FormatInt(r.StartedAt.UnixNano(), 10))
	r.CreatedAt = r.StartedAt
	r.Queue = "schedule"
	r.Attempt = 1
	r.Next = r.StartedAt.Add(interval)
	row, err := s.change(ctx, r.ID, func(cur *Record) error { *cur = r; return nil })
	if err != nil {
		return err
	}
	return s.Schedule(ctx, row.Name, row, interval)
}

type Schedule struct {
	Last       Record `json:"last"`
	IntervalMS int64  `json:"intervalMs"`
}

func (s *Store) Schedule(ctx context.Context, name string, r Record, interval time.Duration) error {
	v, err := json.Marshal(Schedule{r, interval.Milliseconds()})
	if err != nil {
		return err
	}
	return s.client.HSet(ctx, s.prefix+"schedules", name, v).Err()
}

type Heartbeat struct {
	ID          string    `json:"id"`
	Queue       string    `json:"queue"`
	Concurrency int       `json:"concurrency"`
	Seen        time.Time `json:"seen"`
}

func (s *Store) Beat(ctx context.Context, h Heartbeat) error {
	h.Seen = time.Now().UTC()
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	key := s.prefix + "worker:" + h.ID
	_, err = s.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Set(ctx, key, data, 45*time.Second)
		p.ZAdd(ctx, s.prefix+"workers", redis.Z{Member: key, Score: float64(h.Seen.UnixMilli())})
		p.ZRemRangeByScore(ctx, s.prefix+"workers", "-inf", strconv.FormatInt(h.Seen.Add(-45*time.Second).UnixMilli(), 10))
		return nil
	})
	return err
}

type Snapshot struct {
	Counts    map[string]int64    `json:"counts"`
	Runs      []Record            `json:"runs"`
	Recent    []Record            `json:"recent"`
	Workers   []Heartbeat         `json:"workers"`
	Schedules map[string]Schedule `json:"schedules"`
	Audit     []string            `json:"audit"`
}

func fetch[T any](ctx context.Context, c *redis.Client, keys []string) ([]T, error) {
	rows := []T{}
	if len(keys) == 0 {
		return rows, nil
	}
	vals, err := c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for _, v := range vals {
		if raw, ok := v.(string); ok {
			var x T
			if err = json.Unmarshal([]byte(raw), &x); err != nil {
				return nil, err
			}
			rows = append(rows, x)
		}
	}
	return rows, nil
}
func (s *Store) Snapshot(ctx context.Context, state string, offset int64) (Snapshot, error) {
	x := Snapshot{Counts: map[string]int64{}, Schedules: map[string]Schedule{}}
	if state == "" {
		state = "all"
	}
	valid := state == "all"
	p := s.client.Pipeline()
	counts := map[string]*redis.IntCmd{}
	now := time.Now()
	minScore := "(" + strconv.FormatInt(now.UnixMilli(), 10)
	for _, k := range states {
		if state == k {
			valid = true
		}
		counts[k] = p.ZCount(ctx, s.index(k), minScore, "+inf")
	}
	if !valid || offset < 0 {
		return x, errors.New("invalid job filter")
	}
	ids := p.ZRangeArgs(ctx, redis.ZRangeArgs{Key: s.index(state), ByScore: true, Rev: true, Start: "+inf", Stop: minScore, Offset: offset, Count: 100})
	recent := p.LRange(ctx, s.prefix+"recent", 0, 499)
	schedules := p.HGetAll(ctx, s.prefix+"schedules")
	workers := p.ZRevRange(ctx, s.prefix+"workers", 0, 199)
	audit := p.LRange(ctx, s.prefix+"audit", 0, 19)
	if _, err := p.Exec(ctx); err != nil {
		return x, err
	}
	for k, n := range counts {
		x.Counts[k] = n.Val()
	}
	x.Audit = audit.Val()
	for k, v := range schedules.Val() {
		var entry Schedule
		if err := json.Unmarshal([]byte(v), &entry); err != nil {
			return x, err
		}
		x.Schedules[k] = entry
	}
	for _, raw := range recent.Val() {
		var r Record
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			return x, err
		}
		if now.Sub(r.UpdatedAt) < s.retention {
			x.Recent = append(x.Recent, r)
		}
	}
	keys := ids.Val()
	for i, k := range keys {
		keys[i] = s.key(k)
	}
	var err error
	if x.Runs, err = fetch[Record](ctx, s.client, keys); err != nil {
		return x, err
	}
	x.Workers, err = fetch[Heartbeat](ctx, s.client, workers.Val())
	return x, err
}

// Heartbeats registers a worker immediately, then renews its liveness until shutdown.
func (s *Store) Heartbeats(ctx context.Context, h Heartbeat, onError func(error)) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		pulse, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := s.Beat(pulse, h)
		cancel()
		if err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
