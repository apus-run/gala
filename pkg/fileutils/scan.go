package fileutils

import (
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ScanOptions controls [Scan] and [ScanSeq]. The zero value lists every direct child.
// ScanOptions 控制 Scan 和 ScanSeq 的行为。零值列出所有直接子项。
type ScanOptions struct {
	// Patterns are base-name globs in filepath.Match syntax, for example
	// "*.go". An entry is kept if it matches any of them; empty keeps all.
	// Patterns 是按 filepath.Match 语法写的基名 glob，例如 "*.go"。
	// 条目命中任意一个即保留；为空表示全部保留。
	Patterns []string

	// Recursive descends into sub-directories. Symbolic links are never
	// followed, so a link to a directory is not descended into.
	// Recursive 递归进入子目录。符号链接永不跟随，
	// 指向目录的链接也不会被深入。
	Recursive bool

	// FilesOnly leaves directories out of the result (they are still
	// descended into when Recursive is set).
	// FilesOnly 让目录不出现在结果里（Recursive 打开时仍会深入目录）。
	FilesOnly bool

	// Filter, if set, is consulted last; return false to drop the entry.
	// It subsumes any custom matching, e.g. MatchGlob against a relative path.
	// Filter 若设置则最后询问；返回 false 丢弃该条目。
	// 它可以涵盖任何自定义匹配，例如对相对路径用 MatchGlob。
	Filter func(path string, d fs.DirEntry) bool
}

func (o *ScanOptions) accept(path string, d fs.DirEntry) bool {
	if o.FilesOnly && d.IsDir() {
		return false
	}
	if len(o.Patterns) > 0 && !slices.ContainsFunc(o.Patterns, func(p string) bool {
		ok, _ := filepath.Match(p, d.Name()) // patterns are validated before walking | 遍历前已校验模式
		return ok
	}) {
		return false
	}
	return o.Filter == nil || o.Filter(path, d)
}

// Scan lists the entries under root as absolute paths in lexical order. root
// itself is not included. The first error encountered, such as an unreadable
// directory or a malformed pattern, aborts the scan.
// Scan 按字典序列出 root 下的条目（绝对路径），root 本身不在结果里。
// 遇到的第一个错误——如目录不可读或模式非法——会中止扫描。
func Scan(root string, opt ...ScanOptions) ([]string, error) {
	var list []string
	for path, err := range ScanSeq(root, opt...) {
		if err != nil {
			return nil, err
		}
		list = append(list, path)
	}
	slices.Sort(list)
	return list, nil
}

// ScanSeq yields matching entries below root as absolute paths, depth-first
// and in name order within each directory. Breaking stops the walk. The first
// error is yielded once with an empty path and ends the iteration.
// ScanSeq 按目录内名称顺序深度优先地返回匹配条目的绝对路径。提前退出循环即停止遍历。
// 遇到首个错误时，以空路径交付该错误一次并结束迭代。
func ScanSeq(root string, opt ...ScanOptions) iter.Seq2[string, error] {
	var o ScanOptions
	if len(opt) > 0 {
		o = opt[0]
	}
	return func(yield func(string, error) bool) {
		for _, pattern := range o.Patterns {
			if _, err := filepath.Match(pattern, ""); err != nil {
				yield("", err)
				return
			}
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			yield("", err)
			return
		}
		o.walk(absRoot, yield)
	}
}

func (o *ScanOptions) walk(dir string, yield func(string, error) bool) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		yield("", err)
		return false
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if o.accept(path, entry) && !yield(path, nil) {
			return false
		}
		if o.Recursive && entry.IsDir() && !o.walk(path, yield) {
			return false
		}
	}
	return true
}

// SortFiles sorts paths in place: directories first, then files, each group in
// lexical order. Every path is stat-ed once.
// SortFiles 原地排序路径：目录在前、文件在后，各自组内按字典序。
// 每个路径做一次 stat。
func SortFiles(paths []string) {
	isDir := make(map[string]bool, len(paths))
	for _, p := range paths {
		isDir[p] = IsDir(p)
	}
	slices.SortStableFunc(paths, func(a, b string) int {
		if da, db := isDir[a], isDir[b]; da != db {
			if da {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
}
