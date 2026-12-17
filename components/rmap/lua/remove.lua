local v = redis.call("HGET", KEYS[1], ARGV[1])
local removed = false

if v then
   -- Create a set of current values
   local curr = {}
   for s in string.gmatch(v, "[^,]+") do
      curr[s] = true
   end

   -- Remove specified values
   for s in string.gmatch(ARGV[2], "[^,]+") do
      if curr[s] then
         curr[s] = nil
         removed = true
      end
   end

   -- Collect the remaining values
   local newValues = {}
   for key, _ in pairs(curr) do
      table.insert(newValues, key)
   end

   -- Update the hash or delete the key if empty
   if #newValues == 0 then
      redis.call("HDEL", KEYS[1], ARGV[1])
      local msg = struct.pack("ic0", string.len(ARGV[1]), ARGV[1])
      redis.call("PUBLISH", KEYS[2], "del:" .. msg)
      v = ""
   else
      v = table.concat(newValues, ",")
      redis.call("HSET", KEYS[1], ARGV[1], v)
      local msg = struct.pack("ic0ic0", string.len(ARGV[1]), ARGV[1], string.len(v), v)
      redis.call("PUBLISH", KEYS[2], "set:" .. msg)
   end
end

return {v, removed}
