
local previous = redis.call('ZSCORE', KEYS[1], ARGV[1])
if (not previous) or tonumber(ARGV[2]) < tonumber(previous) then
	redis.call('ZADD', KEYS[1], ARGV[2], ARGV[1])
end
redis.call('EXPIRE', KEYS[1], ARGV[3])
return 1
