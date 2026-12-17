-- One wake-up per delivery. A retry can advance it, never postpone it.
local changed = redis.call("ZADD", KEYS[1], "LT", "CH", ARGV[1], ARGV[2])
if changed == 1 then
    redis.call("ZREMRANGEBYRANK", KEYS[1], 65536, -1)
end
return changed
