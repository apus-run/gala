local v = redis.call("HGET", KEYS[1], ARGV[1])
local seen, additions = {}, {}
for item in string.gmatch(v or "", "[^,]+") do
  seen[item] = true
end
for item in string.gmatch(ARGV[2], "[^,]+") do
  if not seen[item] then
    seen[item] = true
    table.insert(additions, item)
  end
end

if not v or #additions > 0 then
  local suffix = table.concat(additions, ",")
  v = (v and v ~= "") and v .. "," .. suffix or suffix
  redis.call("HSET", KEYS[1], ARGV[1], v)
  local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(v), v)
  redis.call("PUBLISH", KEYS[2], "set:" .. msg)
end

return v
