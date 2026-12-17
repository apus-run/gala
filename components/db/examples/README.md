# DB 业务示例

在仓库根目录运行。需要 Go 1.27、cgo 和 C 编译器。两个程序使用独立的 SQLite 内存库，退出时关闭连接。并发测试在测试临时目录里创建数据库文件，便于多个连接池访问同一份数据。

```sh
go run ./components/db/examples/booking
go run ./components/db/examples/members
go test -race -shuffle=on -count=1 ./components/db/examples/...
```

## 活动报名

[运行入口](booking/main.go)为一场活动设置一个名额，两位会员依次报名。[报名逻辑](booking/booking.go)在 `db.TxValue` 里先插入报名，再用一条带有 `remaining > 0` 条件的更新扣减名额。更新没有命中时，返回错误让报名记录一起回滚。

```text
会员 7 收到确认，报名号 1
会员 8 未报名，活动没有可用名额
已报名 1 人，剩余 0 个名额
```

[报名测试](booking/main_test.go)验证四种边界。

| 场景 | 如何验证 |
| --- | --- |
| 8 位会员并发抢最后一个名额 | 只有一人成功。另一个连接池在确认回调中读到该报名，最终仅有一条报名记录，余量为零。 |
| 两人要求一起参加 | 外层事务包住两次报名。第二人失败后，第一人的名额恢复，两人的确认都不会发出。 |
| 副本尚未同步 | 用两个独立的 SQLite 库模拟主库和落后的副本。`db.TrackWrites` 让本次请求的回调读到主库记录，新请求仍读副本。 |
| 通知失败后客户端重发 | `db.ErrAfterCommit` 表示报名已经提交，`TxValue` 返回的 ID 为零。按活动和会员仍能查回报名。相同业务键再次插入会返回 `gorm.ErrDuplicatedKey`，余量保持不变。 |

示例用终端输出模拟通知。`AfterCommit` 回调在当前进程内执行。需要在服务重启后继续投递时，可在报名事务中同时写入待发送事件，由后台任务负责重试。

## 租户成员列表

[运行入口](members/main.go)批量导入两个租户的成员，然后按 `tag=go&sort=-id&limit=1` 查询北区租户。停用最新成员后，重新读取同一页。

```text
停用前 {"items":[{"id":3,"name":"林溪"}],"total":2,"offset":0,"limit":1}
停用后 {"items":[{"id":1,"name":"周宁"}],"total":1,"offset":0,"limit":1}
```

[查询和更新](members/members.go)从认证层接收租户标识。列表用 `jsonexpr.At("tags").Contains(tag)` 匹配完整标签，`where.Sortable` 限制排序列，同名时按主键排序。`Store.List` 返回筛选后的总数，`Page.Map` 只向调用方返回成员 ID 和姓名。

[成员测试](members/main_test.go)逐页核对同名成员和空页，验证请求参数无法覆盖租户，拒绝空租户、非法排序和越界分页。`UpdateFields` 未命中也会返回成功，因此测试还会读回两个租户的成员，确认只有指定成员的 `active` 被置为 `false`。
