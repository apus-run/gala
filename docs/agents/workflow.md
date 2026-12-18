# Goal Workflow Contract (GitHub)

## Repository Contract

- **Tracker:** `github` (`gh` CLI)
- **Default branch:** `main`
- **Build:** `go build ./...`
- **Typecheck:** `go test -run '^$' ./...`
- **Lint:** `make lint`
- **Test:** `go test ./...`
- **Domain docs:** `GLOSSARY.md`, `docs/adr/`（如存在）

根目录命令仅覆盖根模块。子模块使用 Makefile 和 `.github/workflows/` 中对应的验证命令。

## Tracker Operations (`gh`)

- 认证检查：`gh auth status`
- 列出问题：`gh issue list --state open --json number,title,labels,body --limit 100`
- 查看问题：`gh issue view <N> --comments`
- 创建问题：`gh issue create --title "<title>" --body "<body>" --blocked-by <comma-ids> --parent <spec-id>`
- 若 CLI 不支持依赖或父问题参数，在正文写入 `Blocked by: #X` 并注明父问题。
- 创建和检查 PR：`gh pr create --title "<title>" --body "<body>"`、`gh pr view --json baseRefName --jq .baseRefName`、`gh pr checks`
- 合并 PR：`gh pr merge --squash --delete-branch`
- 评论和关闭问题：`gh issue comment <N> --body "<body>"`、`gh issue close <N> --reason completed`
