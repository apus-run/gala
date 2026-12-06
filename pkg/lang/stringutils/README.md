# stringutils

`github.com/apus-run/gala/pkg/lang/stringutils` 提供标识符转换、URL slug、文本预览和子串提取。下面的调用均使用这个导入路径。

## 从字段名生成标签和 URL

| 用途 | 调用 | 结果 |
| --- | --- | --- |
| 生成数据库字段名 | `Snake("HTTPServerID")` | `http_server_id` |
| 生成连字符形式的标识符 | `Kebab("HTTPServerID")` | `http-server-id` |
| 生成小驼峰字段名 | `Camel("user_id")` | `userId` |
| 生成可读标题 | `Headline("HTTPServerID")` | `Http Server Id` |
| 从自然语言生成 slug | `Slug("Café / 春季菜单")` | `café-春季菜单` |

`Snake`、`Kebab`、`Camel` 和 `Headline` 识别缩写与后续单词的边界。`Slug` 将连续的 Unicode 字母和数字视作一个词，所以 `Slug("HTTPServerID")` 得到 `httpserverid`。仅含标点或 emoji 的标题生成空串，调用方可据此选择备用名称。

## 为列表生成预览

| 限制 | 调用 | 结果 |
| --- | --- | --- |
| 保留前两个 Unicode 码点，截断时追加后缀 | `LimitRunes("春季菜单", 2, "…")` | `春季…` |
| 整段结果最多五个 UTF-8 字节 | `Truncate("春季菜单", 5)` | `春` |

`LimitRunes` 的后缀另计。原文刚好放得下时返回原文。组合重音和连写 emoji 可能各占多个码点。`Truncate` 会在完整字符处截断有效 UTF-8，可通过 `WordOriented{}` 按空格选取词边界，省略号计入字节预算。

## 提取子串与处理分隔符

`GetUpTo`、`GetAfter`、`GetAfterLast` 在找不到指定分隔符时返回原串。`GetBetween` 取第一个起始标记和其后第一个结束标记之间的内容，缺少任一标记时返回空串。解析必须含分隔符的字段时，可以用标准库 `strings.Cut` 的布尔返回值判断是否匹配。

`ConsumePrefix` 和 `ConsumeSuffix` 接收字符串指针，匹配成功时移除一次并返回 `true`。`EnsureSuffix` 适合补上缺失后缀，已有的重复后缀会保留。

从仓库的 `pkg/lang` 目录运行 `GOWORK=off go test -run '^Example' -v ./stringutils` 可查看可执行示例。[命名转换示例](naming_test.go) · [子串和预览示例](example_test.go) · [参考文档](https://laravel.com/go/docs/strings)
