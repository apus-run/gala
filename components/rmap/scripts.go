package rmap

import (
	"embed"
	"path"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/apus-run/gala/components/rdb/script"
)

//go:embed lua/*.lua
var luaFiles embed.FS

// Bind once. Each Join and reconnect preloads the same immutable sources.
var sources, mapScripts, loadErr = loadScripts()

func loadScripts() (*script.Set, map[string]*redis.Script, error) {
	s, err := script.LoadFS(luaFiles,
		"lua/append.lua",
		"lua/appendUnique.lua",
		"lua/delete.lua",
		"lua/incr.lua",
		"lua/remove.lua",
		"lua/reset.lua",
		"lua/set.lua",
		"lua/setIfNotExists.lua",
		"lua/testAndDelete.lua",
		"lua/testAndReset.lua",
		"lua/testAndSet.lua",
	)
	if err != nil {
		return nil, nil, err
	}
	names := s.Names()
	handles := make(map[string]*redis.Script, len(names))
	for _, name := range names {
		op := strings.TrimSuffix(path.Base(name), ".lua")
		handles[op], _ = s.Lookup(name)
	}
	return s, handles, nil
}
