-- Token bucket rate limiter. Redis runs it as a single atomic step.
--
-- Redis executes one script at a time, so the read-refill-take-write below
-- can't interleave with another request's, even one from another server.
-- Done as separate commands instead, two requests could both read "1 token
-- left" and both be let through.
--
-- KEYS[1]  the client's bucket: a hash with fields tokens and ts
-- ARGV[1]  capacity: the most tokens the bucket holds (the burst size)
-- ARGV[2]  refill rate, in tokens per second
-- ARGV[3]  tokens this request costs
--
-- Returns {allowed (1 or 0), whole tokens left, ms until enough tokens if denied}

local capacity = tonumber(ARGV[1])
local rate     = tonumber(ARGV[2])
local cost     = tonumber(ARGV[3])

-- Use Redis's clock, not the app server's, so all servers agree on the time.
local t   = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000) -- milliseconds

local bucket = redis.call('HMGET', KEYS[1], 'tokens', 'ts')
local tokens = tonumber(bucket[1])
local ts     = tonumber(bucket[2])
if tokens == nil or ts == nil then
  tokens, ts = capacity, now -- a new client starts with a full bucket
end

-- Add the tokens earned since the last request, but never past capacity.
tokens = math.min(capacity, tokens + math.max(0, now - ts) * rate / 1000)

local allowed, retry_after = 0, 0
if tokens >= cost then
  tokens = tokens - cost
  allowed = 1
else
  retry_after = math.ceil((cost - tokens) * 1000 / rate)
end

redis.call('HSET', KEYS[1], 'tokens', tokens, 'ts', now)
-- Left idle for capacity/rate seconds, the bucket would be full again, which
-- is the same as having no bucket at all. Let Redis delete it then, so idle
-- clients take no memory.
redis.call('PEXPIRE', KEYS[1], math.ceil(capacity * 1000 / rate))

return {allowed, math.floor(tokens), retry_after}
