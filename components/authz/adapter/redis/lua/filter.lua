
 local filter = cjson.decode(ARGV[1])
 local rows = redis.call('lrange', KEYS[1], 0, -1)
 local indices, removed = {}, {}
 for i,text in ipairs(rows) do
  local row = cjson.decode(text)
  if type(row) ~= 'table' or type(row.PType) ~= 'string' or row.PType == '' then
   return redis.error_reply('ERR invalid policy type')
  end
  for field=0,5 do
   local value = row['V'..field]
   if value ~= nil and value ~= cjson.null and type(value) ~= 'string' then
    return redis.error_reply('ERR invalid policy field')
   end
  end
  local matches = true
  for field,value in pairs(filter) do
   local actual = row[field]
   if actual == nil or actual == cjson.null then actual = '' end
   if actual ~= value then matches = false; break end
  end
  if matches then table.insert(indices,i-1); table.insert(removed,text) end
 end
 for _,index in ipairs(indices) do redis.call('lset',KEYS[1],index,'__CASBIN_DELETED__') end
 redis.call('lrem',KEYS[1],0,'__CASBIN_DELETED__')
 for i=2,#ARGV do redis.call('rpush',KEYS[1],ARGV[i]) end
 return removed
