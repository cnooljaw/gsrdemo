# GSR Demo Go 编码规范

目标是让熟悉业务、但不是原作者的开发者能够顺着代码理解流程、状态归属和失败处理。优先简单、直接、可验证的写法，不以行数、文件数或抽象层数衡量质量。

性能优化以已确认的业务规模和可复现瓶颈为依据，预留容量上限不自动成为压测或优化目标。选择方案时一起评估新增状态、消息、调用方式及维护成本，优先采用局部、直白的改动。

## 1. 适用范围

本规范补充 Go 官方约定，适用于本仓库手写的 Go 代码和测试；生成代码由固定版本的工具维护。第 2～4 节为执行规则，其中标明“优先”“按需”的条款允许根据实际场景取舍；第 5 节是评审建议，不作为机械门禁。

文档分工与维护要求统一见 [AGENTS.md 的文档入口](../AGENTS.md#文档入口)；本文件维护代码规则，不重复业务设计、接口契约或运行步骤。

GSR API 以实际依赖版本为准，参考入口见 [GSR 与参考边界](DESIGN.md#21-gsr-与参考边界)。本文件最初参考 GSR 编码规范 revision `b2a9f16ae78da0bade541eabbb39a9144d5e04d2`，现按本项目需要维护；框架内部的开发规则不直接套用到业务代码。

## 2. 书写与命名

### 2.1 文件与格式

- Go 代码经过 `gofmt`。函数之间留一个空行；具名函数使用多行函数体，每行表达一个主要动作，不用分号压缩流程。
- 文件按具体类型或职责命名，例如 `loginservice.go`、`agent.go`、`account_mysql.go`，避免含义过宽的 `service.go`。
- 同一类型确需拆文件时保留类型前缀，如 `agent_login.go`。独立职责优先通过具名字段组合，文件名前缀不代表所有方法都必须挂在同一个类型上。
- 长签名、调用和复合字面量按语义换行。约 120 字符是阅读提示，不是硬性长度限制。

### 2.2 名称表达实际行为

- 使用稳定的业务术语，区分操作、请求、回执和快照。名称同时表达动作和完成程度：`snapshotFor` 组装数据，`applyReceipt` 应用结果，`submitBatch` 提交任务，`pushPlay` 发送出牌事件；提交不等于入账完成，组装快照不等于推送。
- 避免 `data`、`obj`、`tmp`、`ret` 等缺少含义的名称；不同职责不要只靠大小写区分。access 的连接 Service 使用 Agent，内部组件按自身职责命名，不强制统一后缀。
- 缩写遵循 Go 习惯，如 `ID`、`URL`、`HTTP`、`RPC`、`GSR`。
- 同一类型的接收者名称保持一致，不用 `this` 或 `self`。普通 `context.Context` 参数用 `ctx`；`gsr.ServiceContext`、`gsr.CommandContext` 参数用 `self`；未使用的参数用 `_`。
- 消息入口的 `handle...`、`on...` 命名集中见 [消息注册与分发](#33-消息注册与分发)，普通业务方法不套用这些前缀。

### 2.3 控制流与错误

- 错误、无效输入和终止分支优先提前返回；已经 `return`、`continue` 或 `break` 的分支后，不写多余的 `else`。
- 只检查一次调用错误时，可以用 `if err := ...; err != nil`。返回值还参与后续判断时，拆成具名局部变量，不把错误、nil 和业务状态挤进同一个条件。
- 关键业务入口按执行顺序明确列出主要步骤，让读者从入口看清调用链。恢复、提交、交付和清理各有明确意图，不混进通用 `advance` 隐式切换；优先合并只做转发的方法，不为缩短单个函数而增加跳转。
- 错误必须有明确处置方式。使用 `errors.Is`、`errors.As` 或稳定错误码判断，不匹配错误字符串；预期的业务失败和外部故障不使用 panic。
- 需要保留原因时用 `%w` 包装，并补充操作或关键身份；不要多层重复添加没有定位价值的 `failed`。清理阶段需要保留多个错误时，使用 `errors.Join` 等明确的聚合方式。
- 日志由能够决定处置方式的边界记录，避免每层既记录又返回同一个错误。尽力通知等允许失败的操作也要明确后果，不能把忽略错误当作默认写法。

```go
player, err := repository.LoadPlayer(ctx, playerID)
if err != nil {
	return fmt.Errorf("load player %d: %w", playerID, err)
}
if player.Disabled {
	return ErrPlayerDisabled
}
```

### 2.4 注释与文档

- 自然语言注释尽量用中文，说明契约、原因和非显而易见的限制，不复述代码。导出符号提供 Go doc，重点说明调用者需要知道的行为和失败语义。
- TODO 写清未完成事项；需要持续追踪时链接设计文档或任务。
- 需要包级说明时使用 `doc.go`；不为凑文件新增空说明，不在包文档中隐藏初始化或副作用。
- 可执行示例使用带语言标识的代码块，说明执行目录和必要前置条件。重复操作收敛到现有工程入口，不在多份文档复制维护。

## 3. 职责与 GSR 接入

### 3.1 类型、依赖与构造

- 依赖通过明确字段或参数传入；接口由使用者按实际边界定义。存在多实现、测试隔离或模块边界等需要时再引入接口，不为每个具体类型增加一层包装。
- 结构体优先具名组合。只有不会隐藏入口、所有权和生命周期时才使用匿名嵌入；纯规则与值对象不为对称关系强行拆成 Service。
- 组件持有自身职责需要的数据和依赖，不通过完整父 Service 指针任意访问其他组件。共享事实只有一个来源，通过参数或窄能力访问；确需读取最新状态时，再注入读取函数，不能长期把构造时的副本当作当前值。
- 构造函数建立对象必须满足的不变量，可能失败时返回 `error`。同一组件内部必须一致的依赖由构造保证，不要求每个调用方重复组装和校验。
- 明确承担接口职责的类型，在类型定义后紧跟编译期断言；多个接口集中放在一个 `var` 块。断言使用实际的方法集，生产实现与测试替身同样遵守；普通值对象无需人为增加接口。
- `MustXxx` 表示失败会 panic，只用于程序员定义的静态组装；外部输入、配置和运行故障使用普通错误返回。

### 3.2 状态、并发与生命周期

- 每份可变状态只有一个 Service owner。其私有组件由该 Service 串行调用，不因此获得独立 Mailbox、生命周期或并行能力；跨 Service 通过消息访问，引用参数和结果传独立快照。同一次业务动作需要一起提交的内存状态优先放在同一 owner，避免仅为拆分 Service 引入预留、补偿和归属恢复。
- 只保存必要状态，行为相同的状态优先合并；不为 RPC、重试、存储的每个技术步骤增加状态，也不用重复布尔值重建复杂状态机。拆分组件依据实际职责，增加 Service 依据独立等待需求，不为形式对称增加层次。
- `self`、Node 和 Handler 上下文仅在当前回调内使用，不保存到对象，也不借给异步任务。`context.Context` 用于取消、截止时间和请求信息，不充当依赖容器；只有明确的生命周期 owner 才持有用于关闭的根 context/cancel。
- 业务层不启动 goroutine，异步流程使用消息、GSR Timer 或独立 Service。不要用锁或 channel 绕过 Service 的状态所有权。
- 确有 goroutine 的基础设施必须负责取消、等待退出、并发上限和错误归属。channel 只用于实际的通信或队列需要，不作为默认解耦手段。
- 周期唤醒按 GSR 的 `After` 与 Command 约定实现；状态仍由 owner 的 Handler 修改，投递失败和后续调度必须有明确处理。
- 高频选择或批量处理出现实测瓶颈时，按需使用 owner 私有索引、到期队列或有界分批。派生状态与源状态同步维护，分批仍保持原子业务动作的边界；适用条件、续批失败与验证方法见 [性能优化经验](DESIGN.md#94-按需复用的性能优化经验)。
- 资源由创建或显式接管它的 owner 关闭，业务不重复关闭 GSR 托管资源。`self.Exit()` 后立即返回；创建者退出不会自动停止已经创建的 Service。

### 3.3 消息注册与分发

- GSR 内部命令入口使用 `handle...`，客户端协议入口使用 `on...`；组件归属由类型或字段表达，不在每个方法名中重复游戏名。框架要求的 `Handle`、`HandleClientMessage`、`OnStart`、`OnStop` 保留原名。
- Service 显式实现 `Handle`；有业务命令时具名持有 Dispatcher 并转发，无业务命令的 MainService 返回 `ErrUnknownCommand`。客户端 Agent 另显式实现 `HandleClientMessage`，不依靠匿名嵌入提升入口方法。
- 不同业务消息使用独立 CommandID，直接绑定具体处理方法；不在通用 Handler 中用 `kind/type` 字符串建立第二套命令路由。普通玩法规则内部的条件分支不受此限制。
- 注册表每行一个“ID → 方法”，由 `gofmt` 对齐。CommandID 在同一 Service 合并后的表中唯一，不同 Service 可以复用；客户端 MsgID 属于另一个编号空间。重复注册和占用框架保留编号在组装时拒绝，不能按顺序覆盖。
- Service 名称、CommandID 等契约在对应 Service 文件或同目录的命令文件中定义；共享方式见下一节。节点不导入彼此实现。
- 固定组件显式组装。Access Agent 统一注册桌生命周期请求，各组件注册自己的玩法动作和内部推送。同一份组件清单用于注册、进入互斥和断线清理。新增协议同步定义、生成产物与客户端。

```go
func (mole *comMole) CommandHandlers() map[runtime.CommandID]any {
	return map[runtime.CommandID]any{
		moleSnapshotPushCommand:          mole.handleSnapshotPush,
		moleBalanceCorrectionPushCommand: mole.handleBalanceCorrectionPush,
	}
}

func (mole *comMole) ProtocolHandlers() map[uint32]any {
	return map[uint32]any{
		uint32(demopb.MsgId_C2S_HIT): mole.onHit,
	}
}
```

#### 3.3.1 Service 命令与共享契约

- 以 Service 为公开/私有边界，命令不再逐条区分公私。公开 Service 的命令块整体生成共享契约；私有 Service 的命令留在节点内部。未标记的命令块不参与生成；无业务命令的 MainService 无须定义命令块。
- 每个 Service 使用独立命令块，和 Dispatcher 就近维护；块内所有命令都显式赋值。同一 Service 编号唯一，不同 Service 可以复用编号。当前为未部署的 demo，CommandID 可重新整理，无需为已删除接口保留编号；调整时同步生成契约、调用方、测试和协议文档。
- 标记格式为 `//rpc:service <契约包名> public|private [name=<本地名称常量>]`。包名使用小写字母，公开契约包名在仓库中唯一。`name=` 引用同一块内显式定义的非空字符串，生成固定 `ServiceName`；其他项为 uint32 范围的显式整数，首字母大写后导出。生成器只提取常量，不生成 Handler、参数编解码、调用包装或重试策略。
- 契约包名应与现有 Service 名称对应；不同节点有同名 Service 时加节点前缀，例如 `mole` 对应 MoleService，`landlordattack` 对应斗地主 AttackService，避免再引入一套角色名称。
- 固定单实例和服务池生成固定逻辑名称。池成员共享一份契约，数量和成员 ID 由节点配置和运行时管理。动态 Agent 和牌桌省略 `name=`，只生成命令，调用使用业务返回的 ServiceName。NodeID、房号与 ServiceName 的关系见[寻址示例](DESIGN.md#23-service-契约与寻址)。
- 源定义由对应节点维护，`common/rpc/<service>/commands.gen.go` 由工具生成并纳入 Git。所属节点内部优先引用源定义，跨节点调用方引用生成常量；禁止手改生成文件或另抄一份编号。Agent 与游戏接入组件在同包内通过文件和类型组织，直接共享 Agent 命令，不为共享常量增加独立包。工程生成与同步检查命令见 [README](../README.md#开发与验证)。
- 多个游戏共同实现的房间运维命令在 [common/gamenode](../common/gamenode/room.go) 定义一次，各游戏的 Dispatcher 和调用方直接引用这组常量。
- 公开/私有标记控制契约生成，不是 GSR 的访问控制。节点组装决定是否对外发布名称；需要限制本地来源的 Handler 继续执行来源检查，不能依赖常量是否导出。
- 生成检查只保证生成结果与源定义的名称、编号同步，不验证参数顺序、返回类型或完整 Handler 接线。参数、结果、身份及路由由实际入口校验，并以相关业务/通信测试保护；`generate rpc` 或 `check` 通过不能代替真实业务验收。

例如结算写 Service 的源定义：

```go
//rpc:service settlementwrite public name=settlementWriteName
const (
	settlementWriteName = "settlement-write"
	settleBatchCommand runtime.CommandID = 1
	settleEqualGroupCommand runtime.CommandID = 7
)
```

生成后调用方引用 `settlementwrite.ServiceName`、`settlementwrite.SettleBatchCommand` 等。当前入口见 [Service 契约与寻址](DESIGN.md#23-service-契约与寻址)。

#### 3.3.2 新增游戏的接入顺序

先确认业务方案，再按下面的顺序逐节点实现与验证。Service 标记格式见上一节。

| 顺序 | 要完成的工作 | 核对位置与结果 |
| --- | --- | --- |
| 1. 确认职责 | 明确谁持有玩法和座位状态、需要哪些状态、预期规模与执行频率。按状态归属和等待边界决定 Service 与节点划分 | 写明离开何时释放座位和账号占用、是否托管、重登何时交还操作权。涉及资金时明确结算接口、原请求 ID 和恢复时机。规则写入 DESIGN，未实现事项留在末尾 |
| 2. 定义调用契约 | 在 PROTOCOL 按 C/S、跨节点和本地协作列出调用方、目标、顺序参数、结果、错误及重试身份 | 远程参数遵循 GSR 规范类型；固定入口、动态实例或服务池的寻址方式明确 |
| 3. 实现 Service | 将命令定义、Dispatcher 和 Handler 放在对应 Service 附近。房间服务统一用 `roomservice.go`、`roomService`、`newRoomService` | 由 MainService 为同一房间 Service 注册业务名和公共 `room` 名称。复用 [gamenode 的运维命令](../common/gamenode/room.go)注册 `CheckRoomTargetCommand`、`GetRoomStatusCommand`。实例登记、GSR After 续约和排空确认见[斗地主组装示例](../nodes/landlord/main_service.go) |
| 4. 生成 RPC 契约 | 执行 README 的 `generate rpc` 入口，核对 `common/rpc/<service>/commands.gen.go` 后再接调用方 | 跨节点引用生成常量，节点内部优先引用源定义；源定义和产物一并入库，不手改生成文件 |
| 5. 接入客户端协议 | 在 [game.proto](../nodes/access/proto/demo/v1/game.proto) 复用公共桌协议并补玩法消息，按 README 生成 Go/TS 协议 | C/S 的 MsgID 与 Service 的 CommandID 分开。Agent 推送命令统一定义在 [agent.go](../nodes/access/agent.go) 的公开命令块，修改后重新生成 RPC 契约。若用仓库 CLI 演示，在 [index.ts](../typeclient/src/index.ts) 添加 `--game` 选项和入口，并接入玩法请求、推送及快照恢复 |
| 6. 实现接入组件 | 在 access 根目录新增 `com<游戏>.go`，与 Agent 同为 `package main`，实现 `gameComponent` 并加入唯一 `games` 清单 | 参考 [commole](../nodes/access/commole.go)、[comlandlord](../nodes/access/comlandlord.go)。用 `componentDependencies` 读取当前身份。进入 RPC 的错误交 `enterFailure` 分类并保留已知清理路由。关闭边界见 [DESIGN](DESIGN.md#33-失败替换与断线) |
| 7. 配置房间并首次开房 | 按[房间与节点约定](../nodes/online/README.md#滚服控制台)填写节点 YAML 的 `room_id`、[节点地址表](../configs/nodes.yaml)和 [Online 配置](../configs/online-01.yaml)。将新模块加入 [dev.sh](../scripts/dev.sh) 和 [go.work.example](../go.work.example) | 按控制台流程预检并指定接客节点。需要支持客户端省略房号时，在 `default_rooms` 配置默认房号，开房后再验证省略房号的入桌请求 |
| 8. 验证和同步文档 | 补新增行为的关键失败用例，执行工程检查及[实际通信验收](../README.md#同房滚服验收) | 核对 Handler、参数、回执、旧 LoginID 和离桌结果未知。确认未开房拒绝入桌，有原座时跨房请求先恢复原座，释放后才能换房。同房切换后验证新玩家到新节点、原占用按游戏规则保留或释放。涉及托管或资金时，验证离线推进、重登、原结算 ID、实际扣返及排空完成条件 |

**从地鼠 Enter 看一条最小接线**：

1. [game.proto](../nodes/access/proto/demo/v1/game.proto) 定义公共 `EnterTable`。[onEnterTable](../nodes/access/agent_table.go) 向 Online 申请房间占用或读取原占用，再把回执中的实际 NodeID 交给游戏组件。
2. [comMole](../nodes/access/commole.go) 使用生成的 [moleentry 契约](../common/rpc/moleentry/commands.gen.go) Call 地鼠入口，传占用 ID 和是否仅恢复；[房间服务](../nodes/mole/roomservice.go) 核对占用，再 Call [MoleService](../nodes/mole/moleservice.go) 入桌。
3. 组件提取桌 ID，再校验快照和余额；全部通过后 Agent 才响应。地鼠收到未知结果时，即使没有桌 ID，仍按原占用尽力清理。推送由组件的 `CommandHandlers` 注册，Agent 的 `games` 清单统一组装。

新游戏替换自己的协议、Service 和校验，不复制地鼠记账规则。客户端协议生成与 RPC 常量生成是两个独立步骤；以上只展示进入链路，超时、离开及资金边界须按该游戏实际设计补齐。

工程命令统一见 [README](../README.md#开发与验证)，状态与恢复承诺归 [DESIGN](DESIGN.md)，接口字段与调用顺序归 [PROTOCOL](PROTOCOL.md)。

有频繁凑组、周期刷新或批量广播时，按 [性能优化经验](DESIGN.md#94-按需复用的性能优化经验) 检查是否存在无效遍历或长回调；先建立同口径样本，再决定是否增加索引、队列或自身续批。未出现实测需要时，沿用简单实现。

### 3.4 调用、超时与失败

- 按公开 Node、ServiceName、CommandID 和参数契约直接使用 GSR `Call/Send`。远程 Handler 使用 GSR 支持的规范参数类型，不另做内部 Protobuf 编解码；不为简单调用增加包装包或隐式重试。
- `Call` 必须有限等待，及时调用 `cancel` 释放上下文资源。等待会占用当前 Service 的处理边界，不能形成 A 等 B、B 又等 A 的循环；确需独立等待边界时才增加 Service。
- 并行需求先区分执行机制与业务流程。对于独立请求，评估能否保留熟悉的 Call 契约，通过 GSR 服务池提供并行；不要仅为并行就让调用方维护回调地址、结果命令和关联状态，或让基础服务依赖调用方的内部路由。池化前确认状态所有权、顺序和存储并发条件；案例见 [结算服务池的设计取舍](DESIGN.md#93-业务驱动的框架改进结算服务池)。
- `Send` 成功只表示接纳。需要异步完成结果时，显式注册回执消息，并由业务 owner 定义请求关联、结果校验、超时、重复和迟到结果的处理。
- 框架负责运行和通信机制；哪些操作可重试、原操作身份、退避、补偿和恢复边界由业务决定。不要把这些策略藏在通用 RPC 包装或 Runtime 里。
- 需要重试或恢复的操作，在结果未知时保留原身份和内容，不能把超时当作未执行后新建一笔。持久待记录在确认完成后清理；清理失败只重试清理，不能回退终态或重新执行已确认的业务。
- API 和注释说明成功代表提交还是完成，超时后操作是否可能继续；队列和待处理量设上限，重试需限频，并明确故障如何被观察和处置。

### 3.5 配置与外部依赖

- 配置通过明确结构体在加载边界完成默认值填充和校验，业务只接收最终配置，不在运行路径中重新读取文件、环境变量或命令行。
- 配置项较多时优先 Config 结构体；Functional Option 仅在可选项多、组合频繁且确实更清楚时采用。稳定的业务规则留在代码里，不为了灵活而过度配置化。
- 优先标准库。新增第三方依赖要说明实际用途，版本与生成工具固定，锁文件纳入版本管理；密钥和私密配置不提交。配置格式、路径与节点地址表规则见 [AGENTS.md](../AGENTS.md)。

## 4. 测试与验证

### 4.1 测试保护行为

- 每个 `Test...` 前写一句注释，说明它保护的可观察行为。测试关注输入、结果、状态和失败边界，不机械镜像私有方法。
- 新行为先建立关键失败用例；重构先确认已有相关覆盖，不重复验证 GSR 底层契约，也不为可逆、低影响的整理增加无意义测试。
- 新增并发或资源 owner 时，覆盖正常关闭、取消、超时和退出等待；涉及泄漏风险时验证资源最终释放。

### 4.2 按改动范围选择检查

下表是选择依据，不是每次依次执行的流水线。已有更完整验证覆盖同一份未变化代码时，不重复较窄的检查。

| 改动范围 | 需要的检查 |
| --- | --- |
| 纯文档 | diff、格式、相关链接及实现一致性，不运行 Go 测试 |
| 局部代码 | `gofmt` 与最小相关测试；有测试时不额外跑一次仅编译检查 |
| 完整组件、共享测试辅助代码或同包多个相关行为 | 受影响包的测试；静态分析对改动有价值时运行 `go vet` |
| 跨 module 收尾 | 在项目根目录执行 `./scripts/dev.sh check` |
| 并发、共享状态或生命周期变化 | 对受影响包追加 `-race`；不机械扩展到全仓 |
| 通信、存储或恢复能力验收 | 运行对应的真实 TCP、进程或数据库用例，不能以编译通过代替 |

Go 定向命令在对应 module 中执行，替换下例的包路径和测试名；工程脚本在 gsrdemo 根目录执行。仓库包含多个 Go module，根目录的 `go test ./...` 不能代替统一检查。

```shell
# 对应 module：局部验证，按需选择命令。
go test ./path/to/package -run '^TestSpecificBehavior$' -timeout=2m
go test ./path/to/package -timeout=5m
go test -race ./path/to/affected/package -timeout=5m
```

压力、泄漏和外部依赖测试可以由阶段验收或明确需求触发，但不能为了缩短日常检查，把普通正确性测试移出默认测试集。

### 4.3 耗时与结果说明

- 保留 Go 测试缓存，不习惯性运行 `go clean -testcache`；仅在排查缓存、随机性或 flaky 问题时使用 `-count=1`。外部依赖验收还需确认结果确实来自本次运行。
- 定向测试默认预算 2 分钟，包级测试默认 5 分钟；特殊集成或压力用例按已有入口与实际需要执行。`go test -timeout` 限制的是测试二进制运行时间，不是整个命令总耗时。
- 超时或长时间无进展时，先定位具体测试和等待点，不盲目重试，不靠增大 timeout 掩盖死锁或泄漏。明显偏离正常耗时也应检查原因。
- 互不争抢资源的检查可以并行；全仓测试与全仓 race 默认串行。只回收本次启动的进程。
- 分别说明编译通过、测试通过和真实链路验收，汇报实际通过、未运行和未完成的项目；旧成绩不能写成本次验证，未运行真实通信或数据库用例时不宣称对应能力已验收。

## 5. 评审建议

以下问题用于判断是否需要简化，不能只凭行数、层数或原则名称要求重构：

- **流程是否直白？** 读入口能否看清关键步骤；拆分是否减少理解成本，而不是增加转发和跨文件跳转。
- **状态是否集中？** 同一事实是否被多处保存，是否为重试、存储步骤增加了不必要的状态或重复布尔值。
- **边界是否清楚？** 调用者是否必须操作内部表、脏标记或清理顺序；隐藏细节后，成功、失败和资源归属是否仍然明确。
- **抽象是否必要？** 少量相似代码可以保留；提取公共逻辑前确认语义与变化原因相同，不因未来可能扩展而增加接口、泛型或回调。
- **等待是否隔离？** 慢 I/O 或单个热点是否阻塞无关业务；增加组件不能提供独立等待边界，需要结合 Service 和积压上限判断。
- **拆分是否有依据？** 出现独立变化的职责、过深嵌套或需要独立验证的规则时再拆；封装启动、停止和清理流程时保留原顺序、失败阶段及回滚语义。

工具通过只能证明相应检查通过，职责、命名和 API 的阅读成本仍需人工判断。
