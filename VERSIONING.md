# 版本管理

## 标签

```
根模块:  v0.18.0
子模块:  components/db/v0.18.0
```

## 发布

```bash
./scripts/release.sh v0.18.0 --yes
```

## 使用

```bash
go get github.com/apus-run/gala/components/db@v0.18.0
```

## 从 Gala v0.19.0 升级到 v0.19.1

`gala.RequestMetadata` 的值类型由 `string` 改为 `[]string`。批量写入示例为 `gala.WithRequestMetadata(ctx, gala.RequestMetadata{"tenant": {"one"}})`，单键写入改用 `gala.WithRequestMetadataValues(ctx, "tenant", "one")`。

`RequestMetadataKey` 和 `WithRequestMetadataValue` 已移除。读取完整快照请用 `RequestMetadataFromContext`，更新部分键用 `WithRequestMetadata`。若原先用 `RequestMetadataKey.NewContext` 替换全部元数据，请先用 `WithoutRequestMetadata` 移除旧键，再写入新值。v0.19.0 的多值入口 `RequestMetadataLists` 和 `WithRequestMetadataLists` 可继续使用。

---

**核心**: 明确指定版本，避免伪版本 v0.0.0-xxx
