package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Cache wraps Redis and degrades to no-ops when Redis is not configured or unreachable.
type Cache struct {
	rdb *redis.Client
}

func New(url string) (*Cache, error) {
	if url == "" {
		return &Cache{}, nil
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	opts.PoolSize = 20
	opts.ReadTimeout = 2 * time.Second
	opts.WriteTimeout = 2 * time.Second
	return &Cache{rdb: redis.NewClient(opts)}, nil
}

func (c *Cache) Enabled() bool { return c != nil && c.rdb != nil }

func (c *Cache) Client() *redis.Client { return c.rdb }

func (c *Cache) Ping(ctx context.Context) error {
	if !c.Enabled() {
		return errors.New("redis not configured")
	}
	return c.rdb.Ping(ctx).Err()
}

func (c *Cache) Close() error {
	if !c.Enabled() {
		return nil
	}
	return c.rdb.Close()
}

func (c *Cache) GetJSON(ctx context.Context, key string, dst any) (bool, error) {
	if !c.Enabled() {
		return false, nil
	}
	raw, err := c.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, err
	}
	return true, nil
}

func (c *Cache) SetJSON(ctx context.Context, key string, value any, ttl time.Duration) error {
	if !c.Enabled() {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.rdb.Set(ctx, key, raw, ttl).Err()
}

func (c *Cache) Del(ctx context.Context, keys ...string) error {
	if !c.Enabled() || len(keys) == 0 {
		return nil
	}
	return c.rdb.Del(ctx, keys...).Err()
}

// SetNX reports whether the key was set. Without Redis it always reports true.
func (c *Cache) SetNX(ctx context.Context, key string, ttl time.Duration) bool {
	if !c.Enabled() {
		return true
	}
	ok, err := c.rdb.SetNX(ctx, key, 1, ttl).Result()
	return err != nil || ok
}

func GetOrSet[T any](ctx context.Context, c *Cache, key string, ttl time.Duration, compute func() (T, error)) (T, error) {
	var value T
	if hit, err := c.GetJSON(ctx, key, &value); err == nil && hit {
		return value, nil
	}
	value, err := compute()
	if err != nil {
		return value, err
	}
	_ = c.SetJSON(ctx, key, value, ttl)
	return value, nil
}

type GeoResult struct {
	Member     string
	Lat, Lng   float64
	DistanceKm float64
}

func (c *Cache) GeoAdd(ctx context.Context, key, member string, lat, lng float64) error {
	if !c.Enabled() {
		return nil
	}
	return c.rdb.GeoAdd(ctx, key, &redis.GeoLocation{Name: member, Latitude: lat, Longitude: lng}).Err()
}

func (c *Cache) GeoSearch(ctx context.Context, key string, lat, lng, radiusKm float64, count int) ([]GeoResult, error) {
	if !c.Enabled() {
		return nil, errors.New("redis not configured")
	}
	locs, err := c.rdb.GeoSearchLocation(ctx, key, &redis.GeoSearchLocationQuery{
		GeoSearchQuery: redis.GeoSearchQuery{
			Longitude:  lng,
			Latitude:   lat,
			Radius:     radiusKm,
			RadiusUnit: "km",
			Sort:       "ASC",
			Count:      count,
		},
		WithCoord: true,
		WithDist:  true,
	}).Result()
	if err != nil {
		return nil, err
	}
	out := make([]GeoResult, len(locs))
	for i, l := range locs {
		out[i] = GeoResult{Member: l.Name, Lat: l.Latitude, Lng: l.Longitude, DistanceKm: l.Dist}
	}
	return out, nil
}

func (c *Cache) ZRem(ctx context.Context, key string, members ...string) error {
	if !c.Enabled() || len(members) == 0 {
		return nil
	}
	args := make([]any, len(members))
	for i, m := range members {
		args[i] = m
	}
	return c.rdb.ZRem(ctx, key, args...).Err()
}

type RateResult struct {
	Allowed   bool
	Limit     int
	Remaining int
	ResetUnix int64
}

var slidingWindow = redis.NewScript(`
local key = KEYS[1]
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]
redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
local count = redis.call('ZCARD', key)
if count >= limit then
  local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
  return {0, count, tonumber(oldest[2]) + window}
end
redis.call('ZADD', key, now, member)
redis.call('PEXPIRE', key, window)
return {1, count + 1, now + window}
`)

// Allow applies a sliding-window limit. It fails open when Redis is unavailable.
func (c *Cache) Allow(ctx context.Context, key string, limit int, window time.Duration) RateResult {
	open := RateResult{Allowed: true, Limit: limit, Remaining: limit}
	if !c.Enabled() {
		return open
	}
	now := time.Now().UnixMilli()
	member := strconv.FormatInt(now, 10) + "-" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	res, err := slidingWindow.Run(ctx, c.rdb, []string{key}, now, window.Milliseconds(), limit, member).Int64Slice()
	if err != nil || len(res) < 3 {
		return open
	}
	remaining := limit - int(res[1])
	if remaining < 0 {
		remaining = 0
	}
	return RateResult{Allowed: res[0] == 1, Limit: limit, Remaining: remaining, ResetUnix: res[2] / 1000}
}
