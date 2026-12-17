// Package webhooks delivers and verifies Standard Webhooks.
// webhooks 提供 Standard Webhooks 签名投递与接收验签。
//
// # Notes | 说明
//
// Use [NewEngine] with [NewHTTPSender] and either memory.New or
// provider/db.New. For SQLite or PostgreSQL, run Store.Migrate before first use or
// an upgrade. [Engine.RunOnce] fits gala.Tick.Run. [Engine.Run]
// continuously polls and optionally consumes MQ or Redis hints.
// [Engine.Start] and [Engine.Stop] implement the Gala server lifecycle.
// SQLite 或 PostgreSQL 首次安装或升级时显式调用 Store.Migrate。RunOnce 可交给 gala.Tick，
// Run 持续轮询并可接入 MQ 或 Redis 提示。
//
// Responsibilities are split by consumer, in the manner of the standard
// library's small interfaces | 职责按使用方拆分，沿用标准库的小接口风格：
//
//   - Publisher: what business code calls to record an event | 业务代码记录事件所用
//   - Store: what the delivery engine needs to claim and settle deliveries
//     | 投递引擎认领与结算投递所用
//   - Provider: an optional, lossy wake-up transport | 可选的、可丢失的唤醒通道
//   - Sender, Backoff: the replaceable steps of one delivery attempt
//     | 一次投递尝试中可替换的步骤
//   - Verifier, Deduper: verify the raw body and process each source/ID once
//     | [NewReceiver] 先验签，再按可信来源和事件 ID 去重
//
// Polling and hints share [Store.ClaimDue]. A [PublishNotifier] can push new
// delivery IDs after commit. Lost hints are recovered by the periodic sweep.
// 轮询和提示共用 ClaimDue。提交后可通知新投递 ID，丢失提示由轮询兜底。
//
// # Delivery semantics | 投递语义
//
// Delivery is at-least-once. Publish deduplicates by (Tenant, ID). Retries
// preserve webhook-id and payload bytes. Receivers must scope deduplication
// to the verified source and tenant. Ordering is opt-in per store.
// 投递采用至少一次语义。发布按 (Tenant, ID) 幂等，重试保持 webhook-id 和载荷原文。
// 接收方按可信来源、租户和事件 ID 去重。保序由存储显式启用。
package webhooks
