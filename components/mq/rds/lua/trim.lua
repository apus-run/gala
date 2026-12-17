
local function partLess(a, b)
 if #a ~= #b then return #a < #b end
 return a < b
end
local function less(a, b)
 local am, as = string.match(a, '^(%d+)%-(%d+)$')
 local bm, bs = string.match(b, '^(%d+)%-(%d+)$')
 if am ~= bm then return partLess(am, bm) end
 return partLess(as, bs)
end
local groups = redis.call('XINFO', 'GROUPS', KEYS[1])
local floor = nil
local inclusive = false
for _, fields in ipairs(groups) do
 local group = {}
 for i = 1, #fields, 2 do group[fields[i]] = fields[i+1] end
 local bound = group['last-delivered-id']
 if bound == '0' then bound = '0-0' end
 local include = true
 local pending = redis.call('XPENDING', KEYS[1], group.name)
 if pending[1] > 0 and not less(bound, pending[2]) then
  bound = pending[2]
  include = false
 end
 if not floor or less(bound, floor) then
  floor = bound
  inclusive = include
 elseif bound == floor then
  inclusive = inclusive and include
 end
end
if not floor then return 0 end
local removed = redis.call('XTRIM', KEYS[1], 'MINID', floor)
if inclusive then removed = removed + redis.call('XDEL', KEYS[1], floor) end
return removed