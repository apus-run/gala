# 固定席位审批轮

`contrib/approval` 是可选 Go module。它用 `humantask` 派单和保存一次办理，用审批轮事务决定是否通过、退回或终止。Worker 负责继续执行已经提交的结论。

## 使用边界

1. 先执行 `gormstore.Migrate` 和 `humantask.Migrate`，再执行 `approval.Migrate`。后者在 PostgreSQL 或 SQLite 加三张表，分别保存轮次、席位和命令回执。
2. 用 `approval.New(db, workflowStore, client, approval.WithClock(clock))` 装配。传入同库连接，并与 Client 使用同一时钟。模块用现有 `humantask.New` 和 `gormstore.WithTx` 组合事务。
3. 从服务端认证上下文取得 `Actor`。它的 `UserID` 是跨租户的稳定自然人标识，`MemberRef` 是不可复用的机构成员标识。应用负责鉴权、材料披露和撤权。在 `gormstore.Transaction` 内校验授权，再用 `approval.WithTx(tx)` 调用命令。
4. 审批任务的提交和关闭应经过审批服务。应用的办理入口需根据可信的任务绑定分派。原始 `humantask.Submit` 可处理普通任务。示例把材料补交放在普通任务路径，把投票放在审批路径。
5. 对外只暴露接入方授权后的查询。 `Get(ctx, ownerTenantID, roundID)` 是内部读轮次的接口。跨机构场景中，`OpenedTaskIDs` 用于应用建立授权映射，顺序与按席位键排序后的名单一致。

| 模式 | 门槛 | 结束策略 |
| --- | --- | --- |
| **All** | 全体席位同意 | 默认 `collect_all`。使用 `early` 时，门槛已不可能达到就退回。 |
| **Any** | 一个席位同意 | 默认 `early`。第一个有效同意封轮。其他人的退回意见不会单独否决。 |
| **Quorum** | 调用方固定的 K 票 | `early` 在达到 K 或已不可能达到时封轮。`collect_all` 等本轮意见收齐后再判。 |

`Open` 固化名单和材料版本。同一节点在上一轮退回后，使用递增轮次和未使用过的材料版本重新派单。 `Cast` 核对固定席位、机构、成员和版本，在锁定轮次的事务内写办理事实、计算结论并关闭剩余任务。 `End` 支持零票撤回、到期和取消，要求当前 revision。旧轮不能重开。

每个成功命令写一条回执。相同请求 ID、主体和参数返回原回执，复用 ID 修改内容会冲突。回执记录命令当时的结果。当前状态用 `Get` 查询，待办由 `humantask` 查询。 `TaskID` 由服务端关联席位，信号内容不应放入敏感文书正文。

### 同席位转交与撤权

`Transfer` 由已获授权的发起机构成员调用。参数包含旧任务 ID、替补成员、预期轮次 revision、原因和稳定的请求 ID。服务锁定开放轮次，关闭未投票的旧任务，沿用席位键、材料版本、截止时间及 Inbox Token 创建下一代任务。旧代以 `closed` 留存，新代用递增的 `generation` 区分。转交不写投票、不中转 Signal、也不改变门槛。已经投票的席位不能转交。重复请求返回原记录。

应用应在同一个外层事务中锁定案件权限记录，校验替补成员，调用事务绑定的 `Transfer`，撤销旧授权并为新成员签发适合其机构的材料授权。失败时旧任务、代次、授权和回执一并回滚。直接撤权时，应用先撤销材料与办理访问，并从应用待办中过滤旧任务。未投票席位继续计入分母，等正式转交时再关闭旧待办。生效的历史决定继续保留。

### Worker 接入

`approval.Token(runID, nodeKey, roundNo)` 为每轮提供一个共享的 Inbox Token。任务派发后，首次等待登记这个 Token。若请求更早到达，提交返回 `ErrNotReady`，调用方可沿用请求 ID 重试。

Worker 每次收到信号或定时检查后，用新的稳定步骤 ID 读取轮次结论。退回由业务 Handler 开启新材料和新轮次。撤回等终止没有投票信号，示例使用每分钟一次的有限等待来重新检查。应用决定何时发出显式到期命令，并把结论幂等写入对应的材料版本。已决议和已应用是两个状态。

## 四机构复核示例

[v0.21.5 独立接入验收与上线清单](../../docs/approval-v0.21.5-acceptance.md)记录了 SQLite、PostgreSQL 和 RustFS 的验证结果及复跑命令。

从此目录运行：

```sh
GOWORK=off go run ./examples/institution-review
GOWORK=off go test -race ./...
```

A 主办，B 看对账单，C 看脱敏合同，D 看复核提案。样例先跑 All 和 Any，再跑 Quorum 2/3。V1 退回后，A 从普通人工任务补交 V2。第二轮对 B 办理人撤权并将同一席位转交给 C 的替补，替补只能看脱敏材料，门槛仍为 2/3。通过后先显示「已决议，待应用」，Worker 再落一次应用记录。示例用内存 SQLite 和可信的模拟身份。它在应用事务内检查或撤销材料授权，并在写回前比较当前材料版本。

设置 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 为专用 PostgreSQL 测试库 URL，可运行同一组模块集成测试。每个用例使用独立 schema，示例仍使用 SQLite。

并发用例 `TestConcurrentRevocationAndVote` 按两个顺序控制提交点。撤权先提交时拒绝投票且无决定、Signal 残留；投票先提交时保留历史，撤权后拒绝材料访问和再次办理。PostgreSQL 版本同时检查后到连接实际等待案件锁。

### T08 崩溃恢复验收

从此模块运行 `GOWORK=off go test -race -count=1 -run '^TestT08CrashAfter' -v ./examples/institution-review`。三个用例使用持久化 SQLite 文件，或通过 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 使用 PostgreSQL 的专用测试 schema。故障点只存在于测试子进程。

- **业务提交后、Step 记账前**：子进程在 `apply` 成功返回、Journal 尚未记账时退出。新 Worker 扫描并接管后重新执行该 Step，原业务记录仍只有一条，随后流程完成。
- **事务提交后、通知前**：子进程提交 V2 补交、决定和 Signal 后，在通知回调前退出。新 Worker 不补发通知，直接从持久化信号恢复，为第二轮派齐三条待办。继续提交一票触发重放，核对三条任务 ID 都保持不变。
- **通知成功发出后**：子进程通过测试管道发出唤醒，通知调用成功返回后退出。父进程核对收到的唤醒，再用同一请求重试补交，验证决定与 Signal 各只有一条新增记录。新 Worker 扫描派齐三条 V2 待办，重放及处理迟到的唤醒后，任务 ID 保持不变，流程完成且 V2 业务应用仅有一条记录。

### T09 跨机构与材料授权隔离

从此模块运行 `GOWORK=off go test -race -count=1 -run '^TestT09' -v ./examples/institution-review`。设置 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 时在专用 PostgreSQL schema 上执行同样的用例。成员与材料授权都属于示例应用表，核心和适配器表结构保持现状。

- 同一个全局用户在 B、C 两机构各有成员身份和同名任务。列表与材料直读按当前租户、成员引用和用户一起校验，跨机构直读或办理会被拒绝。
- 离职后标记原成员失效。重新加入需要新的成员引用。旧会话和新成员都不能使用旧授权，仅新发给当前成员的任务可见。
- 材料切换到 V2 后，在**保留 V1 开放任务与原授权行**的条件下验证隔离。旧任务从列表消失，直读和办理被拒绝，旧版回执也不能通过重提获取。内部历史仍保留已提交的决定。列表翻过被过滤的原始页，仍能找到合法的新任务。

命令行示例使用模拟身份。T09 的两个 HTTP 用例另行启动 HTTPS 服务，使用 bcrypt 校验登录密码、签发受保护的 Cookie，并通过应用下载路由读取真实的临时文件。会话绑定单个案件的当前材料版本及当时的成员身份，下载直链绑定签发会话和任务。下载请求会再次检查当前成员、版本和材料授权。

- 离职后重放旧 Cookie 返回 `401`，同一用户用新成员身份重新登录后也无法使用旧直链，其他机构的会话仍可读取它获授的材料。
- 换版后旧 Cookie 和旧直链失效。重新登录后可签发新版链接并下载新版文件。即使旧任务、授权行和文件都还保留，也无法重新签发旧版链接。
- 显式登出后重放 Cookie 仍返回 `401`。单独撤销材料授权会使已发出的链接失效，会话仍然有效。材料响应禁止缓存。

HTTP 验收使用示例的案件会话和应用内下载直链。外部身份提供商、对象存储预签名 URL 及检索服务由接入应用另行验收。

### T10 定义升级与显式结转

从本模块运行 `GOWORK=off go test -race -count=1 -run '^TestT10' -v ./examples/institution-review`。设置 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 可在专用 PostgreSQL schema 上复跑。同一套测试使用持久化数据库和两个独立连接模拟滚动升级。

- 旧 Worker 先启动 V1 实例并挂在原等待点。只注册 V2 的 Worker 无法领取已有意见的 V1 实例。兼容 Worker 同时注册 V1、V2，重放 V1 的原步骤和原等待记录，首次执行的材料快照不会重算。
- 新启动的实例显式使用 V2 引用，在新等待点办理。V1 Worker 无法领取该实例。
- V1 显式结转后，源实例保留 V1 定义、等待历史和结转记录，目标 Run 使用 V2 及新的 Token。旧 Token 投给目标时不会入队。使用不同定义版本的流程图投影实例会返回错误。

`TestT10MultiProcessRollingUpgrade` 使用同一测试可执行文件启动独立进程，分别运行只注册 V1、同时注册 V1/V2、只注册 V2 的 Worker。每个进程用自己的连接扫描同一持久化数据库。

- 发布时先启动替换进程，再停止旧进程。兼容 Worker 重放旧实例的 V1 快照和原等待点，新实例使用 V2 定义。
- 模拟回滚时停止新建 V2 实例和 V2-only Worker，恢复 V1-only Worker，并保留兼容 Worker。已有 V1、已有 V2 和回滚期新建的 V1 都可完成。
- 恢复发布后先停止创建 V1 实例。通过分页查询确认仍有等待中的 V1 时拒绝退役。最后一个 V1 显式结转，确认没有待处理或可重试的 V1，唯一开放的待办属于结转后的 V2。退出所有支持 V1 的进程后，仅由 V2-only Worker 完成结转实例和新实例，旧 Journal 仍可查询和投影。

### T11 数据保留与清理

从本模块运行 `GOWORK=off go test -race -count=1 -run '^TestT11' -v ./examples/institution-review`。设置 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 可用专用 PostgreSQL schema 复跑。

| 操作 | Run 与 Journal | 人工任务、决定及应用数据 |
| --- | --- | --- |
| 带 `WithPurgeData` 的 Run 进入终态 | 保留 Run 的终态、属性和 Journal 的操作身份与时间。清除 Run 载荷、Journal 输出、错误详情和 Token。结果读取返回 `ErrPurged`。 | 任务、决定、审批轮、材料授权、业务文件和审计均保留。 |
| `Prune` 清理已过截止的终态实例 | 删除 Run 及引擎拥有的相关数据。完成时间等于截止值的实例和活跃实例均保留。 | 仍可查询任务和决定。决定或审批席位引用的任务仍受外键保护。 |
| 应用按自己的期限清理 | 应用清理与 Run 的保留期独立。 | 验收用临时文件和审计记录演示分开到期：文件可先清理，审计在自己的期限后才清理。任务与决定仍可查询。 |

`TestT11BusinessRetention` 验证复核示例的业务清理作业。文件、在线审计和任务历史分别有保留截止时间。任务历史按已关闭的审批轮清理，等审计归档确认后，事务内移除该轮的授权、命令回执、席位、决定和任务。任务仍被引用时整笔回滚。计划登记时核对 Run 已完成或取消，因此引擎随后执行 `Prune` 不影响业务清理。已应用的业务结果、其他轮次和归档对象继续保留。

对象存储使用不可复用的材料键和条件创建的归档键。删除或归档成功但 ACK 丢失时，重试可以删除已不存在的材料，并在确认归档内容一致后移除在线审计。没有确认归档成功时，在线事件及受其保护的历史仍保留。示例使用未开启版本控制的桶。

默认使用本地文件后端。将 `WORKFLOWS_RETENTION_S3_ENDPOINT`、`WORKFLOWS_RETENTION_S3_ACCESS_KEY` 和 `WORKFLOWS_RETENTION_S3_SECRET_KEY` 指向专用 S3 兼容测试服务，可在真实对象存储上跑同一组验收。测试自行创建和删除独立桶。结合 `WORKFLOWS_APPROVAL_POSTGRES_DSN` 可在真实 PostgreSQL 上复跑。
