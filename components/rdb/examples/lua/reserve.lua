-- One hash per sale and SKU. Keep successful orders for the retry window.
local qty = tonumber(ARGV[2])
if not ARGV[1] or ARGV[1] == "" or not qty or qty <= 0 or qty % 1 ~= 0 then
    return redis.error_reply("INVALID_ORDER")
end
local order = "order:" .. ARGV[1]
local prior = redis.call("HGET", KEYS[1], order)
if prior then
    if tonumber(prior) == qty then return "duplicate" end
    return "conflict"
end
local available = tonumber(redis.call("HGET", KEYS[1], "available") or "0")
if available < qty then return "insufficient" end
redis.call("HSET", KEYS[1], "available", available - qty, order, ARGV[2])
return "reserved"
