
if redis.call('EXISTS', KEYS[1]) == 1 then return redis.error_reply('idgen/redis: state already exists') end
redis.call('HSET', KEYS[1], 'ms', ARGV[1], 'seq', ARGV[2])
return 1
