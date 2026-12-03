package dispatch

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Leases are Redis leases on tickets. The holder is the phase attempt, so a worker for an old
// attempt can never renew or release a newer attempt's lease.
type Leases struct {
	Redis *redis.Client
}

var ErrLeaseLost = errors.New("the ticket lease is held by another attempt or has expired")

func leaseKey(ticket string) string { return "daftpunk:lease:ticket:" + ticket }

var renewScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2]) else return 0 end`)

var releaseScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1]) else return 0 end`)

// Acquire takes the lease on a ticket for holder, or reports false when someone else holds it.
func (l *Leases) Acquire(ctx context.Context, ticket, holder string, ttl time.Duration) (bool, error) {
	return l.Redis.SetNX(ctx, leaseKey(ticket), holder, ttl).Result()
}

// Renew extends the lease when holder still holds it.
func (l *Leases) Renew(ctx context.Context, ticket, holder string, ttl time.Duration) error {
	n, err := renewScript.Run(ctx, l.Redis, []string{leaseKey(ticket)}, holder, ttl.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLeaseLost
	}
	return nil
}

// Release gives the lease up when holder still holds it.
func (l *Leases) Release(ctx context.Context, ticket, holder string) error {
	return releaseScript.Run(ctx, l.Redis, []string{leaseKey(ticket)}, holder).Err()
}
