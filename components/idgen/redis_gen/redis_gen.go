// Package redis_gen allocates numeric IDs through one atomic Redis operation
// per batch. All generators sharing server IDs must use the same Redis state.
// redis_gen 每批通过一次原子 Redis 操作分配数字 ID；共享 server ID 的所有
// 生成器必须使用同一份 Redis 状态。
package redis_gen

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"

	"github.com/apus-run/gala/components/idgen"
	"github.com/apus-run/gala/components/rdb/script"
	"github.com/redis/go-redis/v9"
)

// MaxBatchSize bounds allocation memory and work per call.
// MaxBatchSize 限制单次分配的内存与工作量。
const MaxBatchSize = 65536

// The legacy layout is seconds:32 | milliseconds:10 | sequence:8 | server:14.
// Reserve the sign bit so every returned int64 stays nonnegative.
// 旧布局为 秒:32 | 毫秒:10 | 序列:8 | 服务器:14。保留符号位，返回的 int64 恒非负。
const maxMillis int64 = (1<<31)*1000 - 1

// ErrStateMissing prevents silently recreating a lost allocation history.
// ErrStateMissing 防止静默重建丢失的分配历史。
var ErrStateMissing = errors.New("idgen/redis: allocation state missing; explicit initialization required")

//go:embed lua/*.lua
var luaFiles embed.FS

const (
	// Allocate in (millisecond, sequence) space. Redis TIME handles clock skew.
	// Lua numbers cannot represent every 64-bit ID. Assemble the IDs in Go.
	allocateFile   = "lua/allocate.lua"
	initializeFile = "lua/initialize.lua"
)

var scripts, scriptsErr = script.ReadFS(luaFiles, allocateFile, initializeFile)

// NewIDGenerator constructs a concurrent-safe generator. srvIDs are 14-bit
// partitions, not exclusive machine leases: different processes may share them.
// All producers in a numeric ID domain must share this Redis allocation state.
// Initialize partitions explicitly before generation; preserve their history.
// NewIDGenerator 构造并发安全的生成器。srvIDs 是 14 位分区而非独占的机器租约：
// 不同进程可共用。同一数字 ID 域的所有生产者必须共享这份 Redis 分配状态。
// 生成前请显式初始化分区，并保留其历史。
func NewIDGenerator(client *redis.Client, srvIDs []int64) (idgen.IDGenerator, error) {
	if client == nil {
		return nil, errors.New("idgen/redis: Redis client is required")
	}
	if len(srvIDs) == 0 {
		return nil, errors.New("idgen/redis: at least one server ID is required")
	}
	for _, n := range srvIDs {
		if n < 0 || n > 0x3fff {
			return nil, fmt.Errorf("idgen/redis: invalid server ID %d", n)
		}
	}
	if scriptsErr != nil {
		return nil, fmt.Errorf("idgen/redis: load scripts: %w", scriptsErr)
	}
	return &generator{cli: client, srvIDs: append([]int64(nil), srvIDs...)}, nil
}

type generator struct {
	cli    *redis.Client
	srvIDs []int64
}

// GenID allocates one numeric ID | GenID 分配一个数字 ID.
func (g *generator) GenID(ctx context.Context) (int64, error) {
	ids, err := g.GenMultiIDs(ctx, 1)
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// GenMultiIDs allocates count consecutive numeric IDs | GenMultiIDs 批量分配 count 个连续数字 ID.
func (g *generator) GenMultiIDs(ctx context.Context, count int) ([]int64, error) {
	if count < 0 || count > MaxBatchSize {
		return nil, fmt.Errorf("idgen/redis: count must be in [0, %d]", MaxBatchSize)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if count == 0 {
		return []int64{}, nil
	}
	server := g.srvIDs[rand.IntN(len(g.srvIDs))]
	start, err := g.cli.Eval(ctx, scripts[allocateFile], []string{stateKey(server)}, count, maxMillis).Int64Slice()
	if err != nil {
		if strings.TrimPrefix(err.Error(), "ERR ") == "IDGEN_STATE_MISSING" {
			return nil, ErrStateMissing
		}
		return nil, fmt.Errorf("idgen/redis: allocate: %w", err)
	}
	if len(start) != 2 || start[0] < 0 || start[0] > maxMillis || start[1] < 0 || start[1] > 255 {
		return nil, errors.New("idgen/redis: invalid allocation response")
	}
	if start[0]+(start[1]+int64(count)-1)/256 > maxMillis {
		return nil, errors.New("idgen/redis: allocation exceeds timestamp space")
	}
	ids := make([]int64, count)
	for n := range ids {
		offset := start[1] + int64(n)
		ms := start[0] + offset/256
		ids[n] = (ms/1000)<<32 | (ms%1000)<<22 | (offset%256)<<14 | server
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ids, nil
}

func stateKey(server int64) string {
	return fmt.Sprintf("id_generator:v2:%d", server)
}

// InitializeState explicitly creates a missing Redis partition without replacing
// existing state. Use (0,0) only for a never-used numeric partition. Recovery
// requires a verified last allocated position; a lower seed can repeat IDs.
// InitializeState 显式创建缺失的 Redis 分区，不替换已有状态。(0,0) 仅用于从未
// 使用过的数字分区。恢复需要经过核实的最后分配位置；种子偏小可能重复发号。
func InitializeState(ctx context.Context, client *redis.Client, serverID, lastMillis, lastSequence int64) error {
	if client == nil || serverID < 0 || serverID > 16383 || lastMillis < 0 || lastMillis > maxMillis || lastSequence < 0 || lastSequence > 255 {
		return errors.New("idgen/redis: invalid Redis state initialization")
	}
	if scriptsErr != nil {
		return fmt.Errorf("idgen/redis: load scripts: %w", scriptsErr)
	}
	_, err := client.Eval(ctx, scripts[initializeFile], []string{stateKey(serverID)}, lastMillis, lastSequence).Result()
	return err
}
