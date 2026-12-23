# 审批与人工任务 v0.21.5 独立接入验收

`humantask` 和 `approval` 均在仓库外的新 Go module 中通过 Go 标准代理和空模块缓存取得。验收使用 Go 1.27.5、`GOWORK=off`，未使用 `replace`，`go mod verify` 通过。发布记录见 [PR #17](https://github.com/apus-run/gala/pull/17)。

| 组件 | 解析版本 |
| --- | --- |
| `components/workflows/contrib/humantask` | `v0.21.5` |
| `components/workflows/contrib/approval` | `v0.21.5` |
| `components/workflows`，含 `flowgraph` | `v0.21.4` |
| `components/workflows/contrib/gormstore` | `v0.21.3` |

## 验收结果

| 场景 | SQLite | PostgreSQL 16.15 |
| --- | --- | --- |
| `humantask v0.21.4 → v0.21.5` 存量迁移 | 通过 | UTF8 测试库通过 |
| `humantask v0.21.5` 发布包完整套件 | `-race` 通过 | `-race` 通过 |
| 四机构复核完整路径 | 发布包原示例通过，`TestCrossInstitutionReview` 通过 3 轮 `-race` | 仅替换数据库接线后，原用例通过 `-race`，数据库记录与流程结果一致 |
| T11 引擎清理边界与业务数据清理 | 发布包两个用例各通过 3 轮 `-race` | 发布包两个用例各通过 3 轮 `-race` |

- **存量升级**。先用 `humantask v0.21.4` 写入开放任务和已提交决定。新版同库迁移补齐对账索引，保留任务状态及决定，请求 ID 重试仍返回原决定，旧任务没有自动转为审批轮。取消后待办列表隐藏残留任务，对账补关一条漏关任务，重复执行关闭零条。旧版程序仍能读取已关闭任务和历史决定。
- **跨机构复核**。All 和 Any 通过，V1 的 Quorum 2/3 退回后补交 V2，旧授权随之失效。PostgreSQL 核对到原席位 B 的第一代关闭、转交给 C 的第二代已投票，门槛仍为 2/3。补交决定与 V2 业务应用记录各一条。
- **T11**。两种数据库均连接真实 RustFS 1.0.3。材料、在线审计和任务历史在各自保留期内可读。真实对象 DELETE 或条件 PUT 已执行但丢回执时，重试可完成相应清理。外键阻止任务删除时，决定及审批关联一并回滚，解除阻塞后可重试。引擎 `WithPurgeData` 和 `Prune` 各按自己的范围清理。对象桶未开启版本控制。

### v0.21.4 → v0.21.5 本地隔离演练

使用已发布的 `humantask v0.21.4` 写入合成数据，通过 `pg_dump` 和 `pg_restore` 恢复到本地 PostgreSQL 16.15 的隔离库，再用 `humantask` 和 `approval v0.21.5` 迁移。

- **编码与锁等待**。服务端和客户端编码均为 UTF8。在 `workflow_tasks` 上施加受控锁，`pg_stat_activity` 与 `pg_locks` 记录到一次 `relation` 锁等待，采样值为 169 ms。释放锁后迁移成功。
- **存量比对**。升级前后均为 12 个 Run、36 条任务（开放、已提交、已关闭各 12 条）和 12 条决定，孤立决定为零。任务与决定的行指纹一致。迁移补齐了待办对账索引和审批表。
- **目标前缀内的 T11**。在本地 RustFS 1.0.3 的指定测试桶中，所有测试对象均位于授权前缀下的独立子目录。材料在保留期内可读，到期删除通过。归档写入后读回内容一致，DELETE 或 PUT 丢失成功回执后可幂等重试。任务删除遇到外键阻塞会整笔回滚，解除阻塞后重试通过。前缀外的哨兵对象仍在，隔离库中恢复的任务与决定在 T11 前后的计数及行指纹也一致。

**实际预发仍待确认。** 上述数据及锁等待来自本地合成备份演练。预发需使用获准的生产形态备份与隔离库复核迁移和数据一致性，并在目标对象桶的授权前缀内确认权限、保留、归档及重试行为。

## 可复跑命令

使用 Go 1.27.5 或更新版本。完整复跑还需要 Docker、curl、OpenSSL、Python 3，以及 PostgreSQL 的 `initdb`、`pg_ctl` 和 `psql`。以下各段在同一个专用 shell 中顺序执行。测试使用临时目录、监听 Unix socket 的 PostgreSQL 和仅绑定回环地址的 RustFS。退出该 shell 会停止临时数据库和容器。

这些命令覆盖发行包下载、跨机构复核及 T11。存量迁移请按[升级与回滚顺序](#升级与回滚顺序)中的备份演练步骤，用接入应用的旧版写入并核对真实数据形态。

### 下载发布包

```sh
set -eu
go_root="$(go env GOROOT)"
export GOROOT="$go_root"
export PATH="$GOROOT/bin:$PATH" GOTOOLCHAIN=local GOWORK=off
export GOPROXY='https://proxy.golang.org|direct'
accept_dir="$(mktemp -d /tmp/gala-v0215-accept.XXXXXX)"
export GOMODCACHE="$accept_dir/modcache"
mkdir "$accept_dir/consumer"
cd "$accept_dir/consumer"

go mod init example.com/gala-approval-acceptance
go get github.com/apus-run/gala/components/workflows/contrib/humantask@v0.21.5 \
  github.com/apus-run/gala/components/workflows/contrib/approval@v0.21.5
go mod verify
go list -m -f '{{.Path}} {{.Version}}{{with .Replace}} replace={{.Path}}{{end}}' \
  github.com/apus-run/gala/components/workflows/contrib/humantask \
  github.com/apus-run/gala/components/workflows/contrib/approval \
  github.com/apus-run/gala/components/workflows \
  github.com/apus-run/gala/components/workflows/contrib/gormstore
humantask_dir="$(go list -m -f '{{.Dir}}' github.com/apus-run/gala/components/workflows/contrib/humantask)"
approval_dir="$(go list -m -f '{{.Dir}}' github.com/apus-run/gala/components/workflows/contrib/approval)"
```

### 启动 RustFS 并复跑 SQLite

```sh
s3_container="$(basename "$accept_dir")"
pg_dir="$accept_dir/pgdata"
trap 'pg_ctl -D "$pg_dir" -m fast -w stop >/dev/null 2>&1 || true
docker stop "$s3_container" >/dev/null 2>&1 || true' EXIT

export RUSTFS_ACCESS_KEY="gala$(openssl rand -hex 8)"
export RUSTFS_SECRET_KEY="$(openssl rand -hex 24)"
docker run --rm -d --name "$s3_container" -p 127.0.0.1::9000 \
  -e RUSTFS_ACCESS_KEY -e RUSTFS_SECRET_KEY -e RUSTFS_CONSOLE_ENABLE=false \
  rustfs/rustfs:1.0.3 /data
export WORKFLOWS_RETENTION_S3_ENDPOINT="http://$(docker port "$s3_container" 9000/tcp)"
export WORKFLOWS_RETENTION_S3_ACCESS_KEY="$RUSTFS_ACCESS_KEY"
export WORKFLOWS_RETENTION_S3_SECRET_KEY="$RUSTFS_SECRET_KEY"
curl -fsS --retry 20 --retry-connrefused --retry-delay 1 \
  "$WORKFLOWS_RETENTION_S3_ENDPOINT/health/ready" >/dev/null

unset WORKFLOWS_APPROVAL_POSTGRES_DSN WORKFLOWS_HUMANTASK_POSTGRES_DSN
go -C "$humantask_dir" test -race -mod=readonly -count=1 ./...
go -C "$approval_dir" run -mod=readonly ./examples/institution-review
go -C "$approval_dir" test -race -mod=readonly -count=3 -v \
  -run '^Test(CrossInstitutionReview$|T11)' ./examples/institution-review
```

T11 的业务数据用例应输出 `retention object backend: real S3`。测试会自行创建和删除独立桶。未设置对象存储地址时会回退到本地文件后端。

### 复跑 PostgreSQL 上的人工任务和 T11

```sh
initdb -D "$pg_dir" -U workflow_test -A trust --no-locale --encoding=UTF8
pg_ctl -D "$pg_dir" -l "$accept_dir/postgres.log" \
  -o "-k $accept_dir -c listen_addresses=" -w start
pg_dsn="postgresql://workflow_test@/postgres?host=$accept_dir&sslmode=disable"
pg_demo_dsn="postgresql://workflow_test@/approval_demo?host=$accept_dir&sslmode=disable"
psql "$pg_dsn" -v ON_ERROR_STOP=1 -c 'SHOW server_version' -c 'SHOW server_encoding' \
  -c 'SHOW client_encoding' -c 'CREATE DATABASE approval_demo'

export WORKFLOWS_HUMANTASK_POSTGRES_DSN="$pg_dsn"
export WORKFLOWS_APPROVAL_POSTGRES_DSN="$pg_dsn"
go -C "$humantask_dir" test -race -mod=readonly -count=1 ./...
go -C "$approval_dir" test -race -mod=readonly -count=3 -v \
  -run '^TestT11' ./examples/institution-review
```

### 复跑 PostgreSQL 上的四机构复核

发行包的复核命令固定使用 SQLite。下面在临时副本上用 Go overlay 替换驱动与连接字符串，保留原 Handler、业务断言和发布包缓存。四机构复核使用空的 `approval_demo` 库。

```sh
approval_pg_dir="$accept_dir/approval-pg-demo"
cp -R "$approval_dir" "$approval_pg_dir"
python3 - "$approval_pg_dir" "$accept_dir" <<'PY'
import json
import sys
from pathlib import Path

source = (Path(sys.argv[1]) / "examples/institution-review/main.go").resolve()
root = Path(sys.argv[2]).resolve()
before = 'gorm.Open(sqlite.Open("file::memory:?_pragma=foreign_keys(1)"), &gorm.Config{Logger: logger.Discard})'
after = 'gorm.Open(postgres.Open(os.Getenv("WORKFLOWS_APPROVAL_POSTGRES_DSN")), &gorm.Config{Logger: logger.Discard})'
contents = source.read_text(encoding="utf-8")
driver = '"github.com/glebarez/sqlite"'
if contents.count(before) != 1 or contents.count(driver) != 1:
    raise SystemExit("unexpected database wiring in the published v0.21.5 example")
replacement = root / "postgres-demo-main.go"
replacement.write_text(
    contents.replace(driver, '"gorm.io/driver/postgres"').replace(before, after),
    encoding="utf-8",
)
(root / "postgres-demo-overlay.json").write_text(
    json.dumps({"Replace": {str(source): str(replacement)}}), encoding="utf-8",
)
PY

WORKFLOWS_APPROVAL_POSTGRES_DSN="$pg_demo_dsn" \
  go -C "$approval_pg_dir" test -overlay="$accept_dir/postgres-demo-overlay.json" \
  -race -mod=readonly -count=1 -v -run '^TestCrossInstitutionReview$' ./examples/institution-review

psql "$pg_demo_dsn" -v ON_ERROR_STOP=1 -tA -F '|' <<'SQL'
SELECT mode, state, subject_version FROM approval_rounds ORDER BY mode, subject_version;
SELECT 'applications', count(*), min(version) FROM applied_reviews;
SELECT a.generation, a.target_tenant_id, a.state
FROM approval_assignments a JOIN approval_rounds r ON r.id = a.round_id
WHERE r.node_key = 'proposal' AND r.subject_version = 'v2' AND a.seat_key = 'b'
ORDER BY a.generation;
SELECT 'resubmissions', count(*) FROM workflow_decisions WHERE action = 'resubmit';
SQL
```

预期结果如下。

```text
all|approved|v1
any|approved|v1
quorum|returned|v1
quorum|approved|v2
applications|1|v2
1|B|closed
2|C|voted
resubmissions|1
```

## 升级与回滚顺序

1. **锁定应用依赖**。在应用模块内用 `GOWORK=off go get` 指定上表两个子模块的版本，再运行 `go mod tidy` 和 `go test -race ./...`。
2. **备份及迁移**。在预发使用生产形态备份演练升级和恢复。可先用 `humantask v0.21.4` 派出至少一条开放任务和提交一条决定，再用新版本在同库执行迁移、用原请求 ID 重提，核对决定数、待办与取消对账。迁移顺序是 `gormstore.Migrate → humantask.Migrate → approval.Migrate`。核对对账索引和审批轮次、席位、回执三表。应用单独迁移会话、材料授权、审计和保留计划。
3. **先部署兼容 Worker，再放流量**。保留在途实例使用的 Handler、编解码器、等待点与流程图映射。新实例显式使用新 `DefinitionKey.Version`，已有实例在业务允许时才显式结转。
4. **分批开放业务清理**。先核对目标桶、归档读回与待清理范围，再按租户小批量运行。示例需要在 Run 已完成或取消时登记保留计划，登记后才能放心让引擎 `Prune` 删除该 Run。
5. **在途排空后退役**。回滚时暂停新定义和新审批流量，保留能处理两版定义的 Worker。确认旧定义无活跃、待推进或可重试的失败实例，并完成待办对账后，再下线旧支持。保留仍被在途实例或历史查询引用的表。

## 兼容边界

- `approval v0.21.5` 的验收范围是 SQLite 和 PostgreSQL。此次验证了旧版的历史读取，应用混合版本写入与回滚需要按目标环境演练。旧 `humantask` 任务不会自动补轮或补票。
- PostgreSQL 上线前核对 `server_encoding` 和 `client_encoding`。本轮 SQL_ASCII 临时库在复跑迁移时触发 pgx 的 `client_encoding=UTF8` 错误，使用 UTF8 库后通过。
- 普通任务经 `humantask.Submit`，审批办理经 `approval.Cast`。身份从可信服务端获取，应用在同库事务中检查租户、成员代次、材料版本和动作。提交后唤醒由数据库扫描兜底。
- 引擎的 `WithPurgeData` 和 `Prune` 只按各自契约清理引擎数据。应用单独决定对象、在线审计、归档及任务历史的保留期。审批历史须等归档确认后再清理，并遵循任务、决定和席位的引用顺序。
- 对象验收使用未开启版本控制的 RustFS 1.0.3。材料键不可复用，审计归档采用条件创建并核对内容。版本化桶、对象锁、归档副本和外部身份提供商需要在目标环境验收。保留作业由接入应用调度。

## 上线检查清单

- [ ] 锁定依赖及校验和，在 `GOWORK=off` 下构建并通过预发契约测试。
- [ ] 备份并试恢复，确认 UTF8、迁移顺序、迁移锁等待、各表和索引，抽查存量任务和决定。
- [ ] 验证 All、Any、Quorum、退回重提、同席位转交和撤权，复核旧会话、旧下载链接和旧材料的拒绝路径。
- [ ] 演练外层事务回滚与提交后失联。`ErrNotReady` 保留原请求 ID 重试；PostgreSQL `ErrSignalSnapshot` 在新事务中使用原事件 ID 重试。
- [ ] 核对取消的任务清单，按租户分页对账。失败和缺失 Run 进入人工核对，已提交决定继续保留。
- [ ] 在目标桶核对归档读回、权限和到期边界。验证 DELETE 或 PUT 丢回执及 SQL 外键阻塞后可重试，再开启自动作业。
- [ ] 监控未消费决定时长、终态开放任务数、旧定义未排空实例及归档或清理积压。
- [ ] 演练停止新流量、兼容 Worker 接管和旧定义退役，记录恢复步骤和负责人。
