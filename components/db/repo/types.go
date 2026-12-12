package repo

import (
	"errors"

	"github.com/apus-run/gala/components/db/page"
)

var (
	// ErrRecordNotFound is returned when a record is not found | ErrRecordNotFound 找不到记录时返回。
	ErrRecordNotFound = errors.New("db/repo: record not found")
	// ErrInvalidID is returned when an invalid ID is provided | ErrInvalidID 提供了非法 ID 时返回。
	ErrInvalidID = errors.New("db/repo: invalid id")
	// ErrDuplicateRecord is returned when trying to create a duplicate record | ErrDuplicateRecord 试图创建重复记录时返回。
	ErrDuplicateRecord = errors.New("db/repo: duplicate record")
)

// PaginationMeta contains pagination metadata.
//
// It is an alias of page.Meta, so the JSON shape and the existing call sites
// are unchanged while the normalization rules live in exactly one place.
// PaginationMeta 保存分页元数据。
//
// 它是 page.Meta 的别名：JSON 形状与既有调用点不变，归一规则只在一处维护。
type PaginationMeta = page.Meta
