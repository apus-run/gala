
local kind = redis.call('TYPE', KEYS[1]).ok
if kind ~= 'none' and kind ~= 'stream' then return redis.error_reply('mq/rds: invalid destination stream') end
local now = redis.call('TIME')
local ms = tonumber(now[1])*1000 + math.floor(tonumber(now[2])/1000)
local items = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', ms, 'LIMIT', 0, 128)
for _, data in ipairs(items) do
 redis.call('XADD', KEYS[1], '*', 'data', data)
 redis.call('ZREM', KEYS[2], data)
end
return #items