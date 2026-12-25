package store

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// IdempotencyTTL is how long a ride request can be safely retried.
const IdempotencyTTL = 10 * time.Minute

const idemPending = "pending"

// ErrInProgress means a request with the same key is still being processed.
var ErrInProgress = errors.New("request with this idempotency key is in progress")

func (r *Redis) idemKey(scope, key string) string { return r.prefix + "idem:" + scope + ":" + key }

// BeginIdempotent reserves key. If an earlier request with the same key
// finished, its stored response is returned (replay). If it is still running,
// ErrInProgress. Otherwise ok: the caller proceeds and must Finish or Abort.
func (r *Redis) BeginIdempotent(ctx context.Context, scope, key string) (replay []byte, err error) {
	k := r.idemKey(scope, key)
	set, err := r.rdb.SetNX(ctx, k, idemPending, IdempotencyTTL).Result()
	if err != nil || set {
		return nil, err
	}
	v, err := r.rdb.Get(ctx, k).Bytes()
	switch {
	case errors.Is(err, redis.Nil): // expired between the two calls; treat as new
		return r.BeginIdempotent(ctx, scope, key)
	case err != nil:
		return nil, err
	case string(v) == idemPending:
		return nil, ErrInProgress
	default:
		return v, nil
	}
}

// FinishIdempotent stores the response for later replays.
func (r *Redis) FinishIdempotent(ctx context.Context, scope, key string, response []byte) error {
	return r.rdb.Set(ctx, r.idemKey(scope, key), response, IdempotencyTTL).Err()
}

// AbortIdempotent forgets the key so that a retry runs again (used when the
// request did not create anything, e.g. no driver was available).
func (r *Redis) AbortIdempotent(ctx context.Context, scope, key string) error {
	return r.rdb.Del(ctx, r.idemKey(scope, key)).Err()
}
