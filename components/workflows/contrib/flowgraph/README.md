# 流程图定义与运行态

`flowgraph` 提供前端绘制流程图所需的节点、连线和运行记录。同一流程的图和 Handler 使用相同的定义名称与版本。图可随应用代码登记，也可以从 JSON 加载后校验。Handler 负责实际执行，应用可选择自己的画布和布局算法。

## 声明并校验流程图

下面的两个结束节点表示不同业务结果。审批 Handler 在 `WaitFor("decision", token)` 返回后决定结果。流程图的节点 ID 独立于日志中的操作 ID。

```go
graph, err := flowgraph.New(flowgraph.Definition{
    Key: approval.Key(),
    Nodes: []flowgraph.Node{
        {ID: "start", Label: "发起申请", Kind: flowgraph.Start},
        {
            ID: "review", Label: "人工审核", Kind: flowgraph.Human,
            Operations: []flowgraph.Operation{{Kind: store.OperationWait, ID: "decision"}},
        },
        {ID: "approved", Label: "通过", Kind: flowgraph.End},
        {ID: "rejected", Label: "驳回", Kind: flowgraph.End},
    },
    Edges: []flowgraph.Edge{
        {ID: "submit", From: "start", To: "review"},
        {ID: "pass", From: "review", To: "approved", Label: "同意"},
        {ID: "reject", From: "review", To: "rejected", Label: "驳回"},
    },
})
```

应用处理 `New` 返回的校验错误，再将 `graph.Definition()` 序列化成 JSON。图必须有一个起点和至少一个结束节点，每个节点都应当可从起点到达并有路径通往结束节点。允许有出口的循环，例如退回补正。作者负责保持图边与 Handler 分支语义一致。

## 显示运行进度

1. 用 `Client.Find` 获取已授权查看的实例，按 `run.Definition` 选择对应版本的图。
2. 用 `Client.Journal` 读取一页日志，把同一次实例查询与该实例的日志页交给 `graph.Project(run, page)`。投影校验定义版本，日志页和实例 ID 的配对由查询端保证。前端按 `activity[].node_id` 将活动挂到节点上，并用 `next_after` 继续分页。下一页游标即使在当前页没有绑定活动时也要保留。
3. 同一节点的不同轮次或分支可同时显示。用 `path`、`kind` 和 `operation` 区分日志操作。日志行可原位更新，刷新当前状态时从头读取各页。跨页是连续读取，可以看到扫描期间的更新。

`Operation` 默认精确匹配空路径中的操作。如果补正或复评共用同一操作 ID，可以设置 `AnyPath: true`，将不同作用域中的轮次映射到同一图节点。若同名操作属于不同节点，可按 Journal 返回的 `Key.Path` 绑定具体作用域。重叠绑定会被拒绝。

投影只返回已绑定的操作证据。开始、结束和决策节点可以用于展示静态结构。需要在界面中标出实际分支时，用业务明确记录的结果作为证据。节点没有活动时显示为未观测，边仍展示为流程定义。待办人与办理意见可由业务查询单独提供。
