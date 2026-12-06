# numeric

`github.com/apus-run/gala/pkg/lang/numeric` 的 `Decimal` 适合处理单价、余额和需要保留末尾零的十进制数据。零值为 0；算术方法返回新值，可继续使用原始金额。

## 创建与计算

| 输入 | 调用 | 得到的十进制值 |
| --- | --- | --- |
| 用户输入的字符串 | `Parse("48.00")` | `48.00`，另返回 error |
| 程序中的常量 | `MustParse("1.25e2")` | `125` |
| 整数个单位 | `FromInt(48)` | `48` |
| 整数系数与小数位数 | `New(4800, 2)` | `48.00` |

外部输入用 `Parse` 并检查错误。它接受十进制科学记数法，像 `"1,200.00"` 这样的展示文本会返回错误。`MustParse` 遇到非法输入会 panic，适用于代码中的常量。

`Add`、`Sub` 采用两个操作数中较大的小数位数；`Mul` 将两者的小数位数相加。`Div` 要求指定结果的小数位数。`Div` 和 `Round` 在正负半值处都向远离零的方向舍入。用 `Equal` 或 `Cmp` 比较数值，`1.5` 与 `1.50` 数值相等，`Scale()` 分别返回 1 和 2。

```go
total := numeric.MustParse("7.50")
share := total.Div(numeric.FromInt(4), 2)
fmt.Println(share, total) // 1.88 7.50
```

当除数来自外部输入时，先用 `IsZero` 检查，除以零会 panic。`MaxScale` 为 1000，构造、舍入、除法所需的小数位数或乘积的小数位数超过该值时也会 panic。`Parse` 对超限输入返回错误。展示金额可将 `Decimal` 直接传给 `number.Currency`。[金额展示](../number/README.md)

## JSON 和 SQL

- JSON 输入可以是数字或字符串；输出统一为字符串，例如 `"48.00"`，保留精度和末尾零。解码到已有的 `Decimal` 值时，JSON `null` 会保留原值。
- 写 SQL 参数时，`Value` 返回完整的十进制文本。`Scan` 可读取 `string`、`[]byte`、`int64` 和 `float64`。若驱动已经返回浮点数，只能保留该浮点数可还原的十进制值。需要精确往返时，选择能以文本返回 DECIMAL 或 NUMERIC 的驱动配置。
- 读取可空列时可声明 `var amount *numeric.Decimal`，再调用 `row.Scan(&amount)`。SQL NULL 对应 `nil`，直接调用 `Decimal.Scan(nil)` 会返回错误。

从仓库的 `pkg/lang` 目录运行 `GOWORK=off go test -run '^Example' -v ./numeric` 可运行解析、运算、JSON 和 SQL 示例。[可执行示例](example_test.go)
