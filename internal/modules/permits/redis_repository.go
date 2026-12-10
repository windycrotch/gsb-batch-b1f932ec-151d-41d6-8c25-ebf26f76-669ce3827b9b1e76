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
	usage:<resource>[:<product>[:<tenant>]]   -> hash { active_permits, waiters }

Every check-then-write runs as a Lua script: Redis runs a script start to finish without
running any other command in between, which is what the mutex does for the memory repository.

permit:<id> and idempotency:... get a TTL of (expires_at + permitRetention), refreshed on renewal,
so finished permits don't pile up forever but stay readable for a while after their lease
(GET, repeated release, idempotent acquire retries).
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

/* TTL for a permit's keys: until its lease ends, plus retention */
func permitKeyTTL(p Permit, now time.Time) time.Duration {
	return p.ExpiresAt.Sub(now) + permitRetention
}

func permitKey(id string) string {
	return "permit:" + id
}

/* Idempotency keys are only unique within a product, so the product is part of the key */
func idempotencyRedisKey(productID, key string) string {
	return fmt.Sprintf("idempotency:%s:%s", productID, key)
}

/* Same hierarchy as UsageKey: the resource-level key holds the global count and the waiters */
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

/*
KEYS[1] = idempotency key, KEYS[2] = permit key, KEYS[3..] = usage keys, one per limit check
ARGV[1] = permit JSON, ARGV[2] = permit id, ARGV[3..#KEYS] = limits, in the same order as the usage keys,
ARGV[#KEYS + 1] = TTL of the permit and idempotency keys, in milliseconds

Returns {2, existing id} on a retry, {0, failed check (1-based), usage} when full, {1} when created
*/
var acquireScript = redis.NewScript(`
local existingID = redis.call('GET', KEYS[1])
if existingID then
	return {2, existingID}
end

for i = 3, #KEYS do
	local usage = tonumber(redis.call('HGET', KEYS[i], 'active_permits') or '0')
	if usage >= tonumber(ARGV[i]) then
		return {0, i - 2, usage}
	end
end

local ttl = ARGV[#KEYS + 1]
redis.call('SET', KEYS[2], ARGV[1], 'PX', ttl)
redis.call('SET', KEYS[1], ARGV[2], 'PX', ttl)
for i = 3, #KEYS do
	redis.call('HINCRBY', KEYS[i], 'active_permits', 1)
end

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
	args = append(args, permitKeyTTL(permit, time.Now()).Milliseconds())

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
KEYS[1] = permit key, KEYS[2..] = usage keys of the permit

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

for i = 2, #KEYS do
	redis.call('HINCRBY', KEYS[i], 'active_permits', -1)
end

permit.status = 'released'
data = cjson.encode(permit)
redis.call('SET', KEYS[1], data, 'KEEPTTL')

return data
`)

func (r *redisRepository) removePermit(ctx context.Context, id string) (Permit, error) {
	/* Read first only to know which usage keys to pass; resource, product and tenant never change */
	permit, err := r.loadPermit(ctx, id)
	if err != nil {
		return Permit{}, err
	}

	/* Already released: success again, but the slot was freed the first time */
	if permit.Status != PermitStatusActive {
		return permit, nil
	}

	keys := []string{permitKey(id)}
	for _, usageKey := range permit.usageKeys() {
		keys = append(keys, usageRedisKey(usageKey))
	}

	data, err := releaseScript.Run(ctx, r.client, keys).Text()
	if errors.Is(err, redis.Nil) {
		return Permit{}, errPermitNotFound()
	}
	if err != nil {
		return Permit{}, fmt.Errorf("release permit script: %w", err)
	}

	return decodePermit([]byte(data), nil)
}

/*
KEYS[1] = permit key, KEYS[2] = idempotency key
ARGV[1] = permit JSON as Go read it, ARGV[2] = renewed permit JSON, ARGV[3] = new TTL in ms

Compare-and-swap: write the renewed permit only if the stored one is still exactly what Go read.
If a release (or another renewal) changed it in between, nothing is written.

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

return 1
`)

/*
Renewal needs date math, which is awkward in Lua (dates are stored as text), so:
 1. Go reads the permit and computes the new lease (extendLease)
 2. renewScript writes it only if the permit didn't change since step 1

A change in between means someone else got there first (e.g. a release): we answer 409 and the
client can simply retry, since renewing is safe to repeat.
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

	keys := []string{permitKey(id), idempotencyRedisKey(renewed.ProductID, renewed.IdempotencyKey)}
	result, err := renewScript.Run(ctx, r.client, keys, string(read), string(data), permitKeyTTL(renewed, now).Milliseconds()).Int()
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

/* KEYS[1] = resource-level usage key, ARGV[1] = max waiters. Returns 1 if a slot was taken */
var addWaiterScript = redis.NewScript(`
local waiters = tonumber(redis.call('HGET', KEYS[1], 'waiters') or '0')
if waiters >= tonumber(ARGV[1]) then
	return 0
end

redis.call('HINCRBY', KEYS[1], 'waiters', 1)

return 1
`)

/* Takes a waiter slot for the resource if one is free. On a Redis error it doesn't wait */
func (r *redisRepository) tryAddWaiter(ctx context.Context, resource string, maxWaiters int) bool {
	added, err := addWaiterScript.Run(ctx, r.client, []string{usageRedisKey(UsageKey{Resource: resource})}, maxWaiters).Int()

	return err == nil && added == 1
}

/* Gives back a slot taken by tryAddWaiter; called once the wait ends for any reason */
func (r *redisRepository) removeWaiter(ctx context.Context, resource string) {
	r.client.HIncrBy(ctx, usageRedisKey(UsageKey{Resource: resource}), "waiters", -1)
}
