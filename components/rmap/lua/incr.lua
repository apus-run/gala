redis.call("HINCRBY", KEYS[1], ARGV[1], ARGV[2])
local v = redis.call("HGET", KEYS[1], ARGV[1])
local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(v), v)
redis.call("PUBLISH", KEYS[2], "set:" .. msg)
return v
