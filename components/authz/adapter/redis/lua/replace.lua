
 if redis.call('exists', KEYS[2]) ~= 0 then
  return redis.error_reply('ERR policy staging key already exists')
 end
 local ok, result = pcall(function()
  redis.call('rpush', KEYS[2], ARGV[1])
  redis.call('pexpire', KEYS[2], 300000)
  for i=2,#ARGV do redis.call('rpush', KEYS[2], ARGV[i]) end
  redis.call('persist', KEYS[2])
  return redis.call('rename', KEYS[2], KEYS[1])
 end)
 if not ok then
  redis.pcall('del', KEYS[2])
  return redis.error_reply(tostring(result))
 end
 return result
