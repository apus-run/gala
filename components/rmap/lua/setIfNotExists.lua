local v = redis.call("HGET", KEYS[1], ARGV[1])
if not v then
    redis.call("HSET", KEYS[1], ARGV[1], ARGV[2])
    local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(ARGV[2]), ARGV[2])
    redis.call("PUBLISH", KEYS[2], "set:" .. msg)
    return 1  -- Successfully set the value
end
return 0    -- Value already existed
