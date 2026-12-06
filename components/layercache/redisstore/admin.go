package redisstore

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/apus-run/gala/components/layercache"
)

var _ layercache.CounterStore = (*Store)(nil)

// Keep Redis's integer arithmetic. Returning GET as a bulk string preserves
// all 64 bits even when the result exceeds the precision of a Lua number.
const incrementScript = `local ttl = redis.call('PTTL', KEYS[1])
if ttl == -1 then return -1 end
if ttl <= 0 then return 0 end
redis.call('INCRBY', KEYS[1], ARGV[1])
return redis.call('GET', KEYS[1])`

// Increment preserves the current TTL and disables replay after a lost reply.
func (s *Store) Increment(ctx context.Context, key string, by int64) (int64, bool, error) {
	result, err := s.eval(ctx, incrementScript, key, true, by)
	if err != nil {
		var reply redis.Error
		if errors.As(err, &reply) {
			switch {
			case strings.Contains(reply.Error(), "increment or decrement would overflow"):
				return 0, false, errors.Join(layercache.ErrCounterOverflow, err)
			case strings.Contains(reply.Error(), "not an integer or out of range"), strings.Contains(reply.Error(), "WRONGTYPE"):
				return 0, false, errors.Join(layercache.ErrNotInteger, err)
			}
		}
		return 0, false, err
	}
	switch result {
	case int64(0):
		return 0, false, nil
	case int64(-1):
		return 0, false, layercache.ErrInvalidTTL
	}
	digits, ok := result.(string)
	if !ok {
		return 0, false, layercache.ErrCorrupt
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false, layercache.ErrCorrupt
	}
	return n, true, nil
}
