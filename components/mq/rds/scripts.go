package rds

import (
	"embed"

	"github.com/apus-run/gala/components/rdb/script"
)

//go:embed lua/*.lua
var luaFiles embed.FS

const (
	// Each delayed member includes a unique ID, so identical payloads do not
	// overwrite each other. Redis time avoids producer/scheduler clock
	// disagreement.
	// 每个延迟成员带唯一 ID，相同 payload 不会互相覆盖。使用 Redis 时间，
	// 避免生产者与调度器的时钟分歧。
	scheduleFile = "lua/schedule.lua"

	// XADD precedes ZREM. If destination writes fail, the delayed item remains.
	// Lua serializes competing schedulers; no separate read/remove race exists.
	// 先 XADD 后 ZREM：若写入目标失败，延迟项仍然保留。Lua 串行化竞争的
	// 调度器，不存在单独的读/删竞争。
	promoteFile = "lua/promote.lua"

	// Verify both owner and delivery count: a slow/stale handler cannot ACK or
	// dead-letter a delivery reclaimed by another worker (or a later attempt).
	// A repeated invocation after an uncertain reply sees no pending entry.
	// 同时校验持有者与投递次数：慢的/过期的处理器无法 ACK 或把已被其他 worker
	// （或后续尝试）接管的投递转入死信。不确定应答后的重复调用看不到 pending
	// 条目。
	finishFile = "lua/finish.lua"

	// Compare unsigned 64-bit ID parts as decimal strings, avoiding Lua's floating
	// point precision limit. All reads precede writes in this atomic operation.
	// 以十进制字符串比较无符号 64 位 ID 的各部分，避开 Lua 的浮点精度上限。
	// 该原子操作中所有读取先于写入。
	trimFile = "lua/trim.lua"
)

var scripts, scriptsErr = script.ReadFS(luaFiles, scheduleFile, promoteFile, finishFile, trimFile)
