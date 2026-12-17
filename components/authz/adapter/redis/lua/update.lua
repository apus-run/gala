
	local key = KEYS[1]
	local old = ARGV[1]
	local newRule = ARGV[2]
	local r = redis.call('lrange', key, 0, -1)
	for i=1,#r do
		if r[i] == old then
			redis.call('lset', key, i-1, newRule)
			return true
		end
	end
	return false
