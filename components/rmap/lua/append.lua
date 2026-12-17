local v = redis.call("HGET", KEYS[1], ARGV[1])

-- If the value exists, append the new value, otherwise assign ARGV[2] directly
v = (v and v .. "," .. ARGV[2]) or ARGV[2]

-- Set the updated value in the hash and publish the change
redis.call("HSET", KEYS[1], ARGV[1], v)
local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(v), v)
redis.call("PUBLISH", KEYS[2], "set:" .. msg)

return v
