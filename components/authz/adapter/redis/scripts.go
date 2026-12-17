// Copyright 2017 The casbin Authors. All Rights Reserved.
// Licensed under the Apache License, Version 2.0. See adapter.go.

package redisadapter

import (
	"embed"

	"github.com/apus-run/gala/components/rdb/script"
)

//go:embed lua/*.lua
var luaFiles embed.FS

const (
	filterFile     = "lua/filter.lua"
	updateFile     = "lua/update.lua"
	updateManyFile = "lua/update_many.lua"
	replaceFile    = "lua/replace.lua"
)

var (
	policyScripts, scriptsErr = script.LoadFS(luaFiles, filterFile, updateFile, updateManyFile, replaceFile)

	// Delete and update both validate all stored rows before changing the list.
	filteredPolicyScript, _ = policyScripts.Lookup(filterFile)
	updatePolicyScript, _   = policyScripts.Lookup(updateFile)
	updatePoliciesScript, _ = policyScripts.Lookup(updateManyFile)

	// Publish the complete staging list with RENAME. A lost reply may follow a commit.
	replacePolicyScript, _ = policyScripts.Lookup(replaceFile)
)
