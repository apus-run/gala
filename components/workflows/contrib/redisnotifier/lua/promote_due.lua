
local ids = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
if #ids > 0 then
	redis.call('ZREM', KEYS[1], unpack(ids))
	redis.call('RPUSH', KEYS[2], unpack(ids))
	redis.call('EXPIRE', KEYS[2], ARGV[3])
end
return #ids
