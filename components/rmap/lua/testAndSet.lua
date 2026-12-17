local v = redis.call("HGET", KEYS[1], ARGV[1])
if v == ARGV[2] then
   redis.call("HSET", KEYS[1], ARGV[1], ARGV[3])
   local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(ARGV[3]), ARGV[3])
   redis.call("PUBLISH", KEYS[2], "set:" .. msg)
end
return v
