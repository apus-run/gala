
local current=redis.call("ZSCORE",KEYS[1],ARGV[2])
if not current or tonumber(current)>tonumber(ARGV[1]) then
    redis.call("ZADD",KEYS[1],ARGV[1],ARGV[2])
    redis.call("ZREMRANGEBYRANK",KEYS[1],65536,-1)
end
return 1