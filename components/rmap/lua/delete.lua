local v = redis.call("HGET", KEYS[1], ARGV[1])
redis.call("HDEL", KEYS[1], ARGV[1])
local msg = struct.pack("ic0", string.len(ARGV[1]), ARGV[1])
redis.call("PUBLISH", KEYS[2], "del:" .. msg)
return v
