
	local key = KEYS[1]
	local len = #ARGV/2
	local map = {}
	for i = 1, len, 1 do
		map[ARGV[i]] = ARGV[i + len]
	end
	local r = redis.call('lrange', key, 0, -1)
	for i=1,#r do
		if map[r[i]] ~= nil then
			redis.call('lset', key, i-1, map[r[i]])
		end
	end
	return false
