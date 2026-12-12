// Package sqljson provides JSON column values for database/sql.
// Use [Value] for a nullable typed column, [Array] and [Map] for direct
// indexing, and [Raw] to validate a document and defer decoding.
//
// The zero Value is SQL NULL. [New] marks even a Go zero value as valid.
// To distinguish SQL NULL from the JSON literal null, use Value[*T].
// Array, Map and Raw encode their zero values as [], {} and null respectively.
//
// Value and Scan use deterministic map ordering, encode ordinary nil slices
// and maps as null, store time.Duration as integer nanoseconds, and accept
// case-insensitive field names. JSON documents use the caller's encoding/json/v2
// options. Use [errors.As] to inspect an [Error] without logging its cause.
//
// 包 sqljson 提供适用于 database/sql 的 JSON 列类型。可空列使用 [Value]，
// 需要直接索引时使用 [Array] 或 [Map]，延迟解析文档时使用 [Raw]。
package sqljson
