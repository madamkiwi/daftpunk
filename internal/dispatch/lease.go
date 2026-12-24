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

var ErrLeaseLost = errors.New("the ticket lease is held by another attempt")

func leaseKey(ticket string) string { return "daftpunk:lease:ticket:" + ticket }

var renewScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("pexpire", KEYS[1], ARGV[2]) end
	if redis.call("set", KEYS[1], ARGV[1], "NX", "PX", ARGV[2]) then return 2 end
	return 0`)

var releaseScript = redis.NewScript(`if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1]) else return 0 end`)

// Acquire takes the lease on a ticket for holder, or reports false when someone else holds it.
func (l *Leases) Acquire(ctx context.Context, ticket, holder string, ttl time.Duration) (bool, error) {
	return l.Redis.SetNX(ctx, leaseKey(ticket), holder, ttl).Result()
}

// Renew extends the lease. A lease that is gone (the computer slept past its end, or Redis restarted
// without its data) is taken back, and retaken is true. It fails only when another attempt holds the
// lease. Call it only for an attempt that is still current or whose process is still running.
func (l *Leases) Renew(ctx context.Context, ticket, holder string, ttl time.Duration) (retaken bool, err error) {
	n, err := renewScript.Run(ctx, l.Redis, []string{leaseKey(ticket)}, holder, ttl.Milliseconds()).Int()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, ErrLeaseLost
	}
	return n == 2, nil
}

// Release gives the lease up when holder still holds it.
func (l *Leases) Release(ctx context.Context, ticket, holder string) error {
	return releaseScript.Run(ctx, l.Redis, []string{leaseKey(ticket)}, holder).Err()
}
