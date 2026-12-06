# number

`github.com/apus-run/gala/pkg/lang/number` 将计数、字节数、百分数和金额格式化为展示字符串。输出采用英文格式，千位用逗号，小数点用句点。

## 显示计数和测量值

| 场景 | 调用 | 输出 |
| --- | --- | --- |
| 保留大整数的每一位 | `Format(uint64(9007199254740993))` | `9,007,199,254,740,993` |
| 保留两位小数 | `Format(12.5, 2)` | `12.50` |
| 舍入到百位 | `Format(-1250, -2)` | `-1,300` |
| 缩写计数，每级 1000 | `Abbreviate(2_450_000)` | `2.5M` |
| 显示文件大小，每级 1024 | `FileSize(2560)` | `2.5 KB` |
| 显示百分数 | `Percentage(12.75, 1)` | `12.8%` |
| 显示英文序数 | `Ordinal(112)` | `112th` |

`Format` 默认保留零位小数，恰好一半时向远离零的方向舍入。精度范围是 -1000 至 1000，超出时会 panic。`Percentage` 的参数已经是百分数，传入 `0.5` 并保留一位小数会得到 `0.5%`。

## 金额的输入单位

以元、美元等**主单位**表示的值用 `Currency`。从表单或数据库读出的精确金额可以直接传入 `numeric.Decimal`，舍入发生在展示时，原值仍可用于计算。

```go
price := numeric.MustParse("19.995")
total := price.Mul(numeric.FromInt(3))
fmt.Println(total)                         // 59.985
fmt.Println(number.Currency(total, "USD")) // $59.99
```

以**最小货币单位**保存的有符号整数用 `Cents`。例如同一个整数 `1250` 在 USD、JPY、KWD 下分别显示为 `$12.50`、`¥1,250`、`1.250 KWD`。币种代码会转成大写；已配置符号的币种显示前缀，其余显示代码后缀。未列出小数位数的代码按两位处理。

从仓库的 `pkg/lang` 目录运行 `GOWORK=off go test -run '^Example' -v ./number` 可验证展示结果。[数字展示示例](example_test.go) · [金额计算示例](number_test.go) · [numeric 使用说明](../numeric/README.md) · [参考文档](https://laravel.com/go/docs/strings#numbers)
