local hash = KEYS[1]
local n = (#ARGV - 1) / 2

for i = 2, n + 1 do
    if redis.call("HGET", hash, ARGV[i]) ~= ARGV[i + n] then
        return 0
    end
end

redis.call("DEL", hash)
redis.call("PUBLISH", KEYS[2], "reset:*")
return 1
