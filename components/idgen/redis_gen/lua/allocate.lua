
local count = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
local clock = redis.call('TIME')
local ms = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local seq = 0
local state = redis.call('HMGET', KEYS[1], 'ms', 'seq')
if not state[1] and not state[2] and redis.call('EXISTS', KEYS[1]) == 0 then
 return redis.error_reply('IDGEN_STATE_MISSING')
end
if state[1] or state[2] then
 local lastms, lastseq = tonumber(state[1]), tonumber(state[2])
 if not lastms or not lastseq or lastms < 0 or lastms > limit or lastms ~= math.floor(lastms)
    or lastseq < 0 or lastseq > 255 or lastseq ~= math.floor(lastseq) then
  return redis.error_reply('invalid allocation state')
 end
 if ms <= lastms then ms = lastms; seq = lastseq + 1 end
elseif redis.call('EXISTS', KEYS[1]) == 1 then
 return redis.error_reply('invalid allocation state')
end
if redis.call('PTTL', KEYS[1]) >= 0 then
 return redis.error_reply('allocation state must not expire')
end
ms = ms + math.floor(seq / 256)
seq = seq % 256
local last = seq + count - 1
local endms = ms + math.floor(last / 256)
if ms < 0 or endms > limit then return redis.error_reply('timestamp exhausted') end
redis.call('HSET', KEYS[1], 'ms', endms, 'seq', last % 256)
return {ms, seq}
