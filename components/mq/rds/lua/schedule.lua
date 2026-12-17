
local now = redis.call('TIME')
local at = tonumber(now[1])*1000 + math.floor(tonumber(now[2])/1000) + tonumber(ARGV[2])
return redis.call('ZADD', KEYS[1], at, ARGV[1])