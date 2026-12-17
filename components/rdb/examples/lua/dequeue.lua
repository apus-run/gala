-- Claim a bounded batch before another worker can read the same IDs.
local limit = tonumber(ARGV[2])
if not limit or limit < 1 or limit > 64 or limit % 1 ~= 0 then
    return redis.error_reply("INVALID_BATCH")
end
local ids = redis.call("ZRANGEBYSCORE", KEYS[1], "-inf", ARGV[1], "LIMIT", 0, limit)
if #ids > 0 then
    redis.call("ZREM", KEYS[1], unpack(ids))
end
return ids
