
local p = redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[2], ARGV[2], 1)
if #p == 0 or p[1][2] ~= ARGV[3] or p[1][4] ~= tonumber(ARGV[4]) then return 0 end
if ARGV[5] == 'dead' then
 local kind = redis.call('TYPE', KEYS[2]).ok
 if kind ~= 'none' and kind ~= 'stream' then return redis.error_reply('mq/rds: invalid dead-letter stream') end
 local original = redis.call('XRANGE', KEYS[1], ARGV[2], ARGV[2])
 if #original == 0 then return redis.error_reply('mq/rds: pending message was deleted') end
 local fields = original[1][2]
 table.insert(fields, '_source_id'); table.insert(fields, ARGV[2])
 table.insert(fields, '_attempts'); table.insert(fields, ARGV[4])
 table.insert(fields, '_error'); table.insert(fields, ARGV[6])
 redis.call('XADD', KEYS[2], '*', unpack(fields))
end
return redis.call('XACK', KEYS[1], ARGV[1], ARGV[2])