package permits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

/*
Keys used by the redis repository:

	permit:<id>                               -> permit as JSON
	idempotency:<product>:<idempotency key>   -> permit id
	usage:<resource>[:<product>[:<tenant>]]   -> hash { active_permits }
	waiters:<resource>                        -> set of waiter tokens, one per waiting request
	permit:expiry-index                       -> zset { permit id: score = expires_at in unix ms }

Every check-then-write runs as a Lua script: Redis runs a script start to finish without
running any other command in between, which is what the mutex does for the memory repository.

permit:<id> and idempotency:... get a TTL of (expires_at + permitRetention), refreshed on renewal,
so finished permits don't pile up forever but stay readable for a while after their lease
(GET, repeated release, idempotent acquire retries).

The expiry index lets the reaper fetch only permits whose lease is due (ZRANGEBYSCORE) instead
of scanning every permit key on every tick. A member whose permit key has vanished is removed by
the reaper, so the index heals itself even after a long Redis outage.

The waiters set gets a TTL of the maximum wait plus a safety margin on every add: if a process
dies mid-wait and can't run its removal, the orphaned slot still disappears on its own instead
of filling the waiting line forever.
*/
type redisRepository struct {
	client *redis.Client
}

func NewRedisRepository(client *redis.Client) PermitRepository {
	return &redisRepository{
		client: client,
	}
}

/* How long a permit record outlives its lease in Redis */
const permitRetention = time.Hour

/* Safety margin on top of the policy's max wait when TTL-ing a waiters set */
const waiterTTLSlack = 5 * time.Second

/* How many due permits one reaper step processes, so a large backlog is reclaimed in batches */
const reaperBatchSize = 500

/* TTL for a permit's keys: until its lease ends, plus retention */
func permitKeyTTL(p Permit, now time.Time) time.Duration {
	return p.ExpiresAt.Sub(now) + permitRetention
}

func permitKey(id string) string {
	return "permit:" + id
}

/* Shared zset indexing every active permit by its lease expiry */
func expiryIndexKey() string {
	return "permit:expiry-index"
}

/* Idempotency keys are only unique within a product, so the product is part of the key */
func idempotencyRedisKey(productID, key string) string {
	return fmt.Sprintf("idempotency:%s:%s", productID, key)
}

/* Same hierarchy as UsageKey: the resource-level key holds the global count */
func usageRedisKey(key UsageKey) string {
	redisKey := "usage:" + key.Resource
	if key.ProductID != "" {
		redisKey += ":" + key.ProductID
	}
	if key.TenantID != "" {
		redisKey += ":" + key.TenantID
	}

	return redisKey
}

/* One waiters set per resource; tokens make a removal touch only its own request */
func waitersRedisKey(resource string) string {
	return "waiters:" + resource
}

/*
KEYS[1] = idempotency key, KEYS[2] = permit key, KEYS[3..#KEYS-1] = usage keys, one per limit check,
KEYS[#KEYS] = expiry index
ARGV[1] = permit JSON, ARGV[2] = permit id, ARGV[3..#KEYS-1] = limits, in the same order as the usage keys,
ARGV[#KEYS] = TTL of the permit and idempotency keys, in milliseconds,
ARGV[#KEYS + 1] = lease expiry as unix milliseconds (the index score)

Returns {2, existing id} on a retry, {0, failed check (1-based), usage} when full, {1} when created
*/
var acquireScript = redis.NewScript(`
local existingID = redis.call('GET', KEYS[1])
if existingID then
	return {2, existingID}
end

for i = 3, #KEYS - 1 do
	local usage = tonumber(redis.call('HGET', KEYS[i], 'active_permits') or '0')
	if usage >= tonumber(ARGV[i]) then
		return {0, i - 2, usage}
	end
end

local ttl = ARGV[#KEYS]
redis.call('SET', KEYS[2], ARGV[1], 'PX', ttl)
redis.call('SET', KEYS[1], ARGV[2], 'PX', ttl)
for i = 3, #KEYS - 1 do
	redis.call('HINCRBY', KEYS[i], 'active_permits', 1)
end

redis.call('ZADD', KEYS[#KEYS], ARGV[#KEYS + 1], ARGV[2])

return {1}
`)

/*
Checks every limit and stores the permit as one step, so no other request can slip in between.
A retry with the same (product, idempotency key) gets the original permit back and changes nothing,
even when the limits are full now.
*/
func (r *redisRepository) acquirePermit(ctx context.Context, permit Permit, checks []limitCheck) (Permit, error) {
	data, err := json.Marshal(permit)
	if err != nil {
		return Permit{}, fmt.Errorf("encode permit: %w", err)
	}

	keys := []string{idempotencyRedisKey(permit.ProductID, permit.IdempotencyKey), permitKey(permit.ID)}
	args := []any{string(data), permit.ID}
	for _, check := range checks {
		keys = append(keys, usageRedisKey(check.key))
		args = append(args, check.limit)
	}
	keys = append(keys, expiryIndexKey())
	args = append(args, permitKeyTTL(permit, time.Now()).Milliseconds(), permit.ExpiresAt.UnixMilli())

	result, err := acquireScript.Run(ctx, r.client, keys, args...).Slice()
	if err != nil {
		return Permit{}, fmt.Errorf("acquire permit script: %w", err)
	}

	switch result[0].(int64) {
	case 1:
		return permit, nil
	case 2:
		/* A retry: the permit itself is read outside the script, it can't change identity anyway */
		return r.loadPermit(ctx, result[1].(string))
	default:
		check := checks[result[1].(int64)-1]

		return Permit{}, errCapacityExceeded(permit.Resource, check, int(result[2].(int64)))
	}
}

/*
KEYS[1] = permit key, KEYS[2..#KEYS-1] = usage keys of the permit, KEYS[#KEYS] = expiry index
ARGV[1] = permit id

Returns the permit JSON after the release, nil if the permit doesn't exist.
KEEPTTL: a plain SET would drop the key's TTL.
The status is checked again inside the script so two concurrent releases free only one slot.
*/
var releaseScript = redis.NewScript(`
local data = redis.call('GET', KEYS[1])
if not data then
	return false
end

local permit = cjson.decode(data)
if permit.status ~= 'active' then
	return data
end

for i = 2, #KEYS - 1 do
	redis.call('HINCRBY', KEYS[i], 'active_permits', -1)
end

permit.status = 'released'
data = cjson.encode(permit)
redis.call('SET', KEYS[1], data, 'KEEPTTL')
redis.call('ZREM', KEYS[#KEYS], ARGV[1])

return data
`)

func (r *redisRepository) removePermit(ctx context.Context, id string) (Permit, error) {
	/* Read first only to know which usage keys to pass; resource, product and tenant never change */
	permit, err := r.loadPermit(ctx, id)
	if err != nil {
		return Permit{}, err
	}

	/* Already released or expired: success again, but the slot was freed the first time */
	if permit.Status != PermitStatusActive {
		return permit, nil
	}

	keys := []string{permitKey(id)}
	for _, usageKey := range permit.usageKeys() {
		keys = append(keys, usageRedisKey(usageKey))
	}
	keys = append(keys, expiryIndexKey())

	data, err := releaseScript.Run(ctx, r.client, keys, id).Text()
	if errors.Is(err, redis.Nil) {
		return Permit{}, errPermitNotFound()
	}
	if err != nil {
		return Permit{}, fmt.Errorf("release permit script: %w", err)
	}

	return decodePermit([]byte(data), nil)
}

/*
KEYS[1] = permit key, KEYS[2..#KEYS-1] = usage keys of the permit, KEYS[#KEYS] = expiry index
ARGV[1] = the exact permit JSON Go read before deciding it had expired, ARGV[2] = permit id

Compare-and-swap, the same trick as renewScript: the permit is reclaimed only while Redis still
holds the exact bytes Go evaluated. If a release or a renewal changed the permit in between, the
script changes nothing and the next sweep re-reads the new state. That makes expiry mutually
exclusive with release and renewal: one permit's counters are decremented exactly once.

Returns 1 when reclaimed, 0 when the permit changed or is no longer active, false when missing.
*/
var expireScript = redis.NewScript(`
local stored = redis.call('GET', KEYS[1])
if not stored then
	return false
end

if stored ~= ARGV[1] then
	return 0
end

local permit = cjson.decode(stored)
if permit.status ~= 'active' then
	return 0
end

for i = 2, #KEYS - 1 do
	redis.call('HINCRBY', KEYS[i], 'active_permits', -1)
end

permit.status = 'expired'
redis.call('SET', KEYS[1], cjson.encode(permit), 'KEEPTTL')
redis.call('ZREM', KEYS[#KEYS], ARGV[2])

return 1
`)

/*
removeExpiredPermits is the lease-recovery sweep. The expiry index hands back only permits whose
lease is due; each candidate is re-read and re-checked in Go, then expireScript performs the
transition atomically. A permit renewed before the sweep has a future score and is never listed;
a permit released (or reclaimed by another instance) between the read and the script fails the
compare-and-swap and is skipped, and an index member whose permit key has vanished is removed, so
counters can never go negative, be freed twice, or leave a stale index entry behind.
*/
func (r *redisRepository) removeExpiredPermits(ctx context.Context, now time.Time) (int, error) {
	nowMs := now.UnixMilli()
	reclaimed := 0

	for {
		/* Only due permits, oldest first, in bounded batches */
		ids, err := r.client.ZRangeByScore(ctx, expiryIndexKey(), &redis.ZRangeBy{
			Min:    "-inf",
			Max:    strconv.FormatInt(nowMs, 10),
			Count:  reaperBatchSize,
			Offset: 0,
		}).Result()
		if err != nil {
			return reclaimed, fmt.Errorf("read expiry index: %w", err)
		}
		if len(ids) == 0 {
			return reclaimed, nil
		}

		for _, id := range ids {
			data, err := r.client.Get(ctx, permitKey(id)).Bytes()
			if errors.Is(err, redis.Nil) {
				/* The permit record is gone (evicted after retention) but its index entry lingered */
				if err := r.client.ZRem(ctx, expiryIndexKey(), id).Err(); err != nil {
					return reclaimed, fmt.Errorf("clean stale expiry index entry: %w", err)
				}

				continue
			}
			if err != nil {
				return reclaimed, fmt.Errorf("read permit for expiry: %w", err)
			}

			permit, err := decodePermit(data, nil)
			if err != nil {
				return reclaimed, err
			}
			/*
				Defensive: the index score comes from expires_at, but a renewal that raced the
				listing could have moved the lease. The stored permit is the authority.
			*/
			if permit.Status != PermitStatusActive || now.Before(permit.ExpiresAt) {
				if permit.Status != PermitStatusActive {
					/* Terminal permit still indexed: drop the stale entry */
					if err := r.client.ZRem(ctx, expiryIndexKey(), id).Err(); err != nil {
						return reclaimed, fmt.Errorf("clean terminal expiry index entry: %w", err)
					}
				}

				continue
			}

			keys := []string{permitKey(id)}
			for _, usageKey := range permit.usageKeys() {
				keys = append(keys, usageRedisKey(usageKey))
			}
			keys = append(keys, expiryIndexKey())

			outcome, err := expireScript.Run(ctx, r.client, keys, string(data), id).Int()
			if errors.Is(err, redis.Nil) {
				continue
			}
			if err != nil {
				return reclaimed, fmt.Errorf("expire permit script: %w", err)
			}
			if outcome == 1 {
				reclaimed++
			}
		}

		/* A short batch means everything due was processed; otherwise loop for the next batch */
		if len(ids) < reaperBatchSize {
			return reclaimed, nil
		}
	}
}

/*
KEYS[1] = permit key, KEYS[2] = idempotency key, KEYS[3] = expiry index
ARGV[1] = permit JSON as Go read it, ARGV[2] = renewed permit JSON, ARGV[3] = new TTL in ms,
ARGV[4] = permit id, ARGV[5] = new lease expiry as unix milliseconds

Compare-and-swap: write the renewed permit only if the stored one is still exactly what Go read.
If a release (or another renewal, or the reaper) changed it in between, nothing is written.

Returns 1 when renewed, 0 when the permit changed meanwhile, nil if the permit doesn't exist.
*/
var renewScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if not current then
	return false
end

if current ~= ARGV[1] then
	return 0
end

redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
redis.call('PEXPIRE', KEYS[2], ARGV[3])
redis.call('ZADD', KEYS[3], ARGV[5], ARGV[4])

return 1
`)

/*
Renewal needs date math, which is awkward in Lua (dates are stored as text), so:
 1. Go reads the permit and computes the new lease (extendLease)
 2. renewScript writes it only if the permit didn't change since step 1

A change in between means someone else got there first (e.g. a release or the expiry reaper):
we answer 409 and the client can simply retry, since renewing is safe to repeat. A renewed
permit gets a future index score, so the reaper can never pick it up.
*/
func (r *redisRepository) renewPermit(ctx context.Context, id string, now time.Time, ttl, maxLifetime time.Duration) (Permit, error) {
	read, err := r.client.Get(ctx, permitKey(id)).Bytes()
	permit, err := decodePermit(read, err)
	if err != nil {
		return Permit{}, err
	}

	renewed, err := extendLease(permit, now, ttl, maxLifetime)
	if err != nil {
		return Permit{}, err
	}

	data, err := json.Marshal(renewed)
	if err != nil {
		return Permit{}, fmt.Errorf("encode permit %s: %w", id, err)
	}

	keys := []string{
		permitKey(id),
		idempotencyRedisKey(renewed.ProductID, renewed.IdempotencyKey),
		expiryIndexKey(),
	}
	result, err := renewScript.Run(
		ctx, r.client, keys,
		string(read), string(data), permitKeyTTL(renewed, now).Milliseconds(),
		id, renewed.ExpiresAt.UnixMilli(),
	).Int()
	if errors.Is(err, redis.Nil) {
		return Permit{}, errPermitNotFound()
	}
	if err != nil {
		return Permit{}, fmt.Errorf("renew permit script: %w", err)
	}
	if result == 0 {
		return Permit{}, apperror.New(http.StatusConflict, apperror.CodeConflict, "Permit changed while renewing, retry", nil, true)
	}

	return renewed, nil
}

/* Turns a GET result into a permit; redis.Nil becomes NOT_FOUND */
func decodePermit(data []byte, err error) (Permit, error) {
	if errors.Is(err, redis.Nil) {
		return Permit{}, errPermitNotFound()
	}
	if err != nil {
		return Permit{}, fmt.Errorf("get permit: %w", err)
	}

	var permit Permit
	if err := json.Unmarshal(data, &permit); err != nil {
		return Permit{}, fmt.Errorf("decode permit: %w", err)
	}

	return permit, nil
}

func (r *redisRepository) loadPermit(ctx context.Context, id string) (Permit, error) {
	return decodePermit(r.client.Get(ctx, permitKey(id)).Bytes())
}

func (r *redisRepository) getPermit(ctx context.Context, id string) (Permit, error) {
	return r.loadPermit(ctx, id)
}

/*
One page = one SCAN call + one MGET, using SCAN's own cursor as the page cursor.

  - SCAN returns some permit keys and the cursor to continue from (0 = finished)
  - limit is passed as SCAN's COUNT, which is a hint: a page can be a bit bigger or smaller
  - filters are applied after fetching, so a page can be short (even empty) with more pages left
  - no ordering guarantee
*/
func (r *redisRepository) listPermits(ctx context.Context, filter PermitFilter) (PermitPage, error) {
	cursor, _ := strconv.ParseUint(filter.Cursor, 10, 64) /* Validated as numeric by the handler; "" = 0 */

	keys, next, err := r.client.Scan(ctx, cursor, permitKey("*"), int64(filter.Limit)).Result()
	if err != nil {
		return PermitPage{}, fmt.Errorf("scan permits: %w", err)
	}

	page := PermitPage{Permits: make([]Permit, 0, len(keys))}
	if next != 0 {
		page.NextCursor = strconv.FormatUint(next, 10)
	}
	if len(keys) == 0 {
		return page, nil
	}

	values, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return PermitPage{}, fmt.Errorf("mget permits: %w", err)
	}

	for _, value := range values {
		data, ok := value.(string)
		if !ok {
			continue /* Expired between SCAN and MGET */
		}

		permit, err := decodePermit([]byte(data), nil)
		if err != nil {
			return PermitPage{}, err
		}
		if filter.matches(permit) {
			page.Permits = append(page.Permits, permit)
		}
	}

	return page, nil
}

/* The interface has no error return, so a failed read counts as 0 */
func (r *redisRepository) getCurrentResourceUsage(ctx context.Context, key UsageKey) int {
	usage, err := r.client.HGet(ctx, usageRedisKey(key), "active_permits").Int()
	if err != nil {
		return 0
	}

	return usage
}

/*
KEYS[1] = waiters set, ARGV[1] = waiter token, ARGV[2] = max waiters, ARGV[3] = set TTL in ms.
The set only accepts the token while it has fewer than maxWaiters members, so a full waiting
line rejects immediately instead of queueing.
*/
var addWaiterScript = redis.NewScript(`
if redis.call('SCARD', KEYS[1]) >= tonumber(ARGV[2]) then
	return 0
end

redis.call('SADD', KEYS[1], ARGV[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])

return 1
`)

/*
Takes a waiter slot for the resource if one is free. The TTL covers the longest possible wait
plus slack: a process that dies while waiting can't keep its slot past the wait it would have
used anyway. On a Redis error it doesn't wait (fail closed).
*/
func (r *redisRepository) tryAddWaiter(ctx context.Context, resource, token string, maxWaiters int, ttl time.Duration) bool {
	if ttl <= 0 {
		ttl = waiterTTLSlack
	}

	added, err := addWaiterScript.Run(
		ctx,
		r.client,
		[]string{waitersRedisKey(resource)},
		token, maxWaiters, ttl.Milliseconds(),
	).Int()

	return err == nil && added == 1
}

/*
KEYS[1] = waiters set, ARGV[1] = waiter token. SREM on a token means a removed request can't
delete another waiter's slot, and an empty set is deleted so it doesn't linger.
*/
var removeWaiterScript = redis.NewScript(`
local removed = redis.call('SREM', KEYS[1], ARGV[1])
if removed == 1 and redis.call('SCARD', KEYS[1]) == 0 then
	redis.call('DEL', KEYS[1])
end

return removed
`)

/* Gives back exactly this request's slot; a missing token changes nothing, so the count can't go negative */
func (r *redisRepository) removeWaiter(ctx context.Context, resource, token string) {
	removeWaiterScript.Run(ctx, r.client, []string{waitersRedisKey(resource)}, token)
}
