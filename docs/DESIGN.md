# GSR Demo 系统设计

本文描述当前代码已经实现的职责、调用链、数据归属和故障边界，不记录开发过程、提交历史或逐轮测试成绩。未实现及待确认的工作统一放在[最后一节](#11-后续工作)。协议字段见 [PROTOCOL.md](PROTOCOL.md)，运行与验证命令见 [README.md](../README.md)，编码规则见 [GO-CODE-STYLE.md](GO-CODE-STYLE.md)。

## 1. 系统范围与节点职责

Demo 包含多人打地鼠、三人随机房斗地主和定海麻将，使用示例银子。客户端统一连接 access。

| 节点 | 当前职责 | 主要状态或存储 |
| --- | --- | --- |
| access | MAC WebSocket 接入、每连接 Agent、Token 登录、游戏协议转发与推送 | 当前 UserID/LoginID、连接地址、各游戏路由；无权威钱包或玩法状态 |
| login | 密码认证、平台 AccessToken 的签发/校验/撤销 | MySQL 账号；Redis Token 摘要、UserID 和过期时间 |
| online | 登录位置、游戏占用、节点租约、房间接客分配 | 内存保存当前连接，Redis 保存占用、租约和房间分配 |
| mole | 分桌、共享地鼠、即时内存记账、批量提交及余额校正 | 组状态和余额投影；Redis 源批次与确认统计 |
| landlord | 凑桌、叫抢出牌、局末三人结算与待请求恢复 | 本桌内存状态；Redis 待结算请求 |
| dhmj | 四人随机凑桌、回合裁决、局末结算与待请求恢复 | 目录与单桌内存状态；Redis 待结算请求 |
| settlement | 通用银子变更、事务、幂等和查询 | MySQL 钱包、操作索引、批次明细与回执 |

默认部署为两个 access 实例和其余各一个节点。三个游戏均提供同房双节点配置，并共享 settlement。路由显式配置，游戏热点操作由持有状态的 Service 处理。节点之间按服务名、命令和参数契约通信。

## 2. 工程与运行模型

### 2.1 GSR 与参考边界

- 各节点使用独立 Go module，固定 `github.com/cnooljaw/gsr v1.0.4`；源码位于节点根目录。`common` 提供共享配置、生成的 RPC 契约及对应生成工具，`typeclient` 是独立 TypeScript 项目；本地 replace 仅指向本仓库 common。
- 节点由 `gsr.Run + MainService` 启动。MainService 创建、命名 Service 并打开 Cluster，组装完成后可以退出，已创建的 Service 和监听继续运行。三个游戏节点的 MainService 保留用于续约。外部 MySQL/Redis 客户端由宿主创建，Run 返回后关闭。
- 每份可变状态归一个 Service，普通组件由其 owner 串行调用。独立 Service 提供独立 Mailbox 和等待边界；组件拆分不提供并行能力。业务使用 GSR `Call/Send/After`，不保存回调上下文或启动业务 goroutine。
- 客户端使用 Protobuf Registry/Envelope，Cluster 使用 GSR 的规范 Go 参数。节点地址集中在 [nodes.yaml](../configs/nodes.yaml)，实例 YAML 通过 `nodes_file` 引用；相对路径基于配置文件目录。
- GSR 接入依据为 v1.0.4 的[开发指南](https://github.com/cnooljaw/gsr/blob/v1.0.4/docs/guides/APPLICATION.md)、[Cluster 教程](https://github.com/cnooljaw/gsr/blob/v1.0.4/docs/guides/CLUSTER.md)及 ADR [0012](https://github.com/cnooljaw/gsr/blob/v1.0.4/docs/adr/0012-node-capabilities-and-service-logging.md)、[0013](https://github.com/cnooljaw/gsr/blob/v1.0.4/docs/adr/0013-client-protocol-boundaries.md)。

GSR、nbgameserver、ServerLogic/hlddz 和 GoServerActorFsm 的相邻仓库只读。斗地主的普通牌型与叫抢流程参考 nbgameserver/gameofhlddz、ServerLogic/hlddz；地鼠分桌与时间线参考 GoServerActorFsm。参考实现不构成兼容目标，也不引入 C/Lua 运行依赖；修改边界见 [AGENTS.md](../AGENTS.md)。

### 2.2 身份与操作标识

| 标识 | 含义与作用域 |
| --- | --- |
| UserID | MySQL 账号的稳定身份；与钱包主键对应 |
| AccessToken | 认证后签发的平台凭据，用于建立登录，不代表某条在线连接 |
| LoginID | 每次成功登录生成的随机身份，用于隔离旧连接、旧操作和迟到解绑 |
| AccessNode + AgentName | 跨节点推送地址；不使用临时 ServiceID 作为远程业务地址 |
| RoomID（`room_id`） | 全局唯一的房号，供客户端选房，例如 `1002` |
| NodeID（`game_node`） | Cluster 路由名，例如 `landlord-04`。地址在 `nodes.yaml`，游戏准入和恢复使用实际占用中的 NodeID |
| 实例 ID（`instance_id`） | 进程启动身份。同一 NodeID 重启会取得新实例 ID，用于核对租约、滚服预检和排空确认 |
| ClaimID | Online 为一个账号保留的游戏占用身份。释放时按原身份核对 |
| TableID（`table_id`） | 游戏节点中的桌标识，用于匹配快照和事件 |
| Membership | 斗地主、定海麻将的入座身份，用于核对预留和隔离迟到清理 |
| ActionID / Turn | 地鼠客户端请求身份 / 牌桌操作轮次，用于检查重复或迟到操作 |
| OperationID / BatchID | 财务原子操作身份 / 结算请求批次身份，重试不得改 ID 或内容 |

### 2.3 Service 契约与寻址

节点的业务命令定义在对应 Service 文件或附近。公开 Service 按整块命令生成共享契约，私有 Service 只保留节点内定义；节点内部优先使用源常量，跨节点引用 `common/rpc/<service>`。维护规则与生成入口见 [Service 命令与共享契约](GO-CODE-STYLE.md#331-service-命令与共享契约)。

| 节点角色 | 示例 NodeID | 公开契约包 | ServiceName |
| --- | --- | --- | --- |
| login | `login` | `auth`、`token` | 固定名称 `auth`、`token` |
| online | `online` | `online` | 固定名称 `online` |
| settlement | `settlement` | `settlementwrite`、`settlementread` | 固定池名 `settlement-write`、`settlement-read`，由 GSR 选择成员 |
| access | `access-01` | `accessagent` | 登录位置中的动态 AgentName |
| mole | `mole-01` | `moleentry`、`mole` | 房间服务 `mole-entry`、玩法服务 `mole`。TableID 随玩法参数传递 |
| landlord | `landlord-04` | `landlord`、`landlordattack` | 房间服务 `landlord`、该服务返回的动态牌桌 `service_name` |
| dhmj | `dhmj-01` | `dhmj`、`dhmjattack` | 房间服务 `dhmj`、该服务返回的动态牌桌 `service_name` |

例如玩家选择斗地主房间 `1002`，Online 返回 `game_node=landlord-04` 时，Access 使用 `landlord-04`、`landlordrpc.ServiceName` 和 `landlordrpc.ResolveCommand` 发起 Call，参数为 UserID、LoginID。房间服务返回牌桌 `service_name` 后，Access 在同一节点直呼本桌。运维通过该节点的公共 `room` 服务预检和查询进度。 [真实入桌调用](../nodes/access/component_table.go) · [房间运维命令](PROTOCOL.md#游戏节点房间运维)

固定入口生成 `ServiceName`，动态实例只生成命令。三款游戏在 Go 中使用 [table.ID](../common/table/id.go)，跨节点与客户端字段使用字符串 `table_id`。Handler 按各自的调用约定校验消息来源、身份与参数。

新增游戏从职责确认、命令定义与生成，到同包组件接入和实际验证的顺序，见 [新增游戏的接入顺序](GO-CODE-STYLE.md#332-新增游戏的接入顺序)。

## 3. 接入、认证与登录

### 3.1 连接与协议入口

[access MainService](../nodes/access/main_service.go) 打开 Cluster 并创建 `SecurityModeMAC` Gate。Gate 拥有连接和 I/O，每条连接创建一个 [Agent](../nodes/access/agent.go)。当前模板监听本机 WS；MAC 提供传输认证，不提供加密。

一条连接使用一个 protocolDispatcher 和一个 commandDispatcher：客户端帧进入 `HandleClientMessage`，内部命令进入显式 `Handle`。Agent 只保存会话身份、连接能力和组件路由，不保存手牌、地鼠目标或权威余额。连接与出站队列上限由 access YAML 配置。

客户端协议集中在 [game.proto](../nodes/access/proto/demo/v1/game.proto)，由现有 `generate access` 入口生成 Go/TS 产物。客户端 MsgID 和内部 CommandID 是两个编号空间；注册与冲突检查见[编码规范](GO-CODE-STYLE.md#33-消息注册与分发)。

### 3.2 密码认证与 Token 登录

认证和登录是两个独立步骤：

1. `PasswordAuth`：Agent 调用 `login/auth`。AuthService 查询 MySQL 账号、验证密码，再本地 Call TokenService 签发凭据，返回 UserID、AccessToken、过期时间；此时不填写 Agent 登录身份，也不绑定 Online。
2. `Login`：Agent 调用 `login/token` 校验平台 Token，生成新 LoginID，向 Online 绑定服务端填写的连接地址。成功后保存会话身份；若替换了旧位置，Send 通知旧 Agent 按原 LoginID 退出。

[AuthService](../nodes/login/authservice.go) 和 [TokenService](../nodes/login/tokenservice.go) 使用独立 Mailbox，调用方向仅为 Auth → Token，密码 SQL 等待不会占用 TokenService。账号由 `-create-user` 管理入口显式创建；当前示例使用无盐 SHA-256 密码摘要。

[Token 存储](../nodes/login/token_redis.go) 使用 32 字节安全随机数并作 Base64URL 编码。Redis key 包含 Token 的 SHA-256 摘要，value 只保存 UserID 和过期时间，记录与 TTL 原子写入；不保存明文 Token 或内存凭据副本。默认有效期 24 小时，可配置 1 秒至 7 天；校验不续期。

重复认证可以产生多个有效 Token。普通断线不撤销 Token；显式 Revoke 只影响后续登录，不代替踢线。已登录连接不逐消息访问 Redis，也不会在 Token 过期时自动退出。Redis 不可用时拒绝新认证凭据或新 Token 登录；Redis 数据丢失后需要重新认证。

### 3.3 失败、替换与断线

- 一条连接只允许成功登录一次。客户端的 UserID、LoginID 和后端路由由服务端决定，游戏入口要求已经登录。
- [clientErrorPolicy](../nodes/access/agent_failure.go) 通过 `protocol.WithErrorPolicy` 在 Agent 组装时注册。未响应的认证/登录失败、未知进入和非法后端回包先设置 `closing`，选择 `ReplyErrorAndClose`；Dispatcher 只编码一次安全 ErrorResponse，保留原 RequestID，交给 Gate `SendAndClose`。普通业务拒绝仍选择 `ReplyError`，业务 Handler 继续返回原错误。
- 进入流程通过保留原错误的私有标记交给错误策略，不在 Agent 中硬编码各游戏的进入 MsgID。超时、取消、链路故障及未分类 Handler 失败不能证明未加入；业务明确拒绝、邮箱满和明确未接纳/目标消失仍返回原错误。斗地主和麻将的 Join 结果未知时保留桌地址，地鼠保留占用 ID，断线后尽力向对应入口 Leave，再按 LoginID 条件 Unbind。游戏仍可能有在途操作，未确认时留给后续原桌恢复来核对。
- `HandleClientMessage` 在 closing 时丢弃已入邮箱的后续客户端请求，必要清理 Command 仍正常处理。选择关闭后不立即 Exit/Close，等待原 `ClientDisconnectedCommand`，尽力 Leave、条件 Unbind 后退出；OnStop 幂等 Close。清理失败不代表后端未加入。
- Gate 沿用默认一秒总预算，覆盖当前写入、旧队列、末帧和关闭；写完立即关闭，接纳失败/写失败/超时仍有界关闭。SendAndClose 的 nil 只表示接纳，不保证客户端送达；无可靠 RequestID、已知 Notify 或错误编码失败只关闭，不伪造响应。请求已成功响应后的错误、Handler panic 不保证经过错误策略。正式边界见 GSR [发送后关闭指南](https://github.com/cnooljaw/gsr/blob/v1.0.4/docs/guides/SEND-AND-CLOSE.md)。
- Bind 失败或超时时，Access 按候选 LoginID 尽力清理，再结束连接。Bind 可能已经替换 Online 的旧位置，此时旧 Agent 可能尚未收到通知。后续由一次显式登录生成新 LoginID、重建位置。
- 普通断线依次调用游戏组件 Disconnect、按 LoginID 条件 Unbind，然后清空身份并退出。OnStop 关闭连接。进程骤停时，Online 或游戏目录可能暂留旧位置，后续由显式登录或入桌覆盖。

同账号换连接时，有三个不同的时点。

| 时点 | 行为 |
| --- | --- |
| Online 完成 Bind | 新 LoginID 成为当前在线位置。之后 Online 按新 LoginID 校验占用查询和申请，原游戏占用继续保留。新 Agent 用 `Send` 尝试通知旧 Agent，限时一秒读取原游戏提示，再返回登录结果。读取失败时仍可登录。 |
| 旧 Agent 处理 `ReplacedCommand` | 收到命令且 LoginID 匹配后，旧 Agent 执行断线清理，通过 `Exit` 结束服务，由 `OnStop` 关闭旧连接。迟到的 `Unbind` 只能清理匹配旧 LoginID 的位置。 |
| 游戏节点更新座位 | 牌桌沿用本桌当前的 LoginID 校验操作。旧连接成功离桌或原座恢复换成新 LoginID 后，旧连接失去该座操作权。迟到的旧离桌按旧身份核对，新座保持有效。 |

实现见 [Agent 登录与清理](../nodes/access/agent_login.go)、[Online 绑定与解绑](../nodes/online/onlineservice.go)。原游戏提示与准入流程见[公共桌协议](PROTOCOL.md#13-公共桌协议)。

### 3.4 多游戏组合与客户端行为

Agent 通过唯一 `games` 清单组装 [comMole](../nodes/access/commole.go)、[comLandlord](../nodes/access/comlandlord.go) 和 [comDhmj](../nodes/access/comdhmj.go)。同包组件实现 [gameComponent](../nodes/access/component.go) 的入桌、快照和离桌；有准备阶段的组件另实现 `ReadyTable`。`Entered` 由当前连接的桌路由推导，用于分发和断线清理。已知路由在回包校验失败或结果未知时仍可用于清理。

[账号准入](../nodes/access/agent_table.go)以 Online 的占用结果为准。普通入桌统一通过 `ClaimRoomGameCommand` 原子申请房间占用，省略房号时由 Online 选默认房；恢复请求只读原占用。Online 确认目标游戏的占用后，Agent 清除本连接缓存的其他游戏路由。申请结果未知时保留当前路由。斗地主和麻将共用 [joinNamedTable](../nodes/access/component_table.go) 在占用指定的实际节点查目录，再直呼本桌。Agent 保存实际房间供回包，使用节点和桌地址分发操作及断线清理。后续每个玩法动作仍由游戏核对桌上的 LoginID。客户端流程见[公共桌协议](PROTOCOL.md#13-公共桌协议)和 [Online RPC](PROTOCOL.md#23-online-登录与房间准入)。

组件通过 [componentDependencies](../nodes/access/component.go) 读取当前身份快照、执行有界 Call 和向客户端 Push。入桌准入由 Agent 统一检查。[组装器](../nodes/access/agent_handlers.go) 集中注册 Agent 的认证、登录和桌请求，合并各游戏的注册表。组装时拒绝空白或重复的游戏名、重复编号及占用 Gate 断线命令。每条推送按命令编号直接绑定处理方法，完整列表见 [Access 回调协议](PROTOCOL.md#29-回调-access快照校正与旧登录替换)。

这些业务命令同属一个 Agent Service，统一在 [agent.go](../nodes/access/agent.go) 定义；Agent 与游戏组件直接引用同包源常量，远端节点引用生成的 `accessagent` 契约。Agent 名称由连接启动时生成，契约不包含固定 ServiceName。Gate 断线事件使用框架命令。

TypeScript CLI 完成密码认证再 Token 登录，也可显式保存 0600 Token 文件。银子和身份使用 bigint。地鼠按绝对余额和 revision 接受更新，收到 accepted 后继续玩法。只有明确的 `target_unavailable` 拒绝会触发重新选目标，结果未知时停止操作并保留 ActionID。斗地主与定海麻将按事件更新场景，缺号时用快照恢复，局末等待本人结算回执。

## 4. Online 位置目录

单个 [OnlineService](../nodes/online/onlineservice.go) 管理以下状态，处理期间不调用其他节点。

- **登录位置**在内存。Bind 替换位置，Lookup 读取位置，Unbind 只清除匹配的 LoginID。Online 重启后靠显式登录重建，桌内动作校验桌上的登录身份，不持续查 Online。
- **游戏占用**在 Redis。每个 UserID 最多一条，换连接或解绑不删除。Online 只向房号匹配且持有有效租约的接客节点分配新占用。读取或申请时用一次 Redis 原子操作核对节点房号和实例租约，按访问清除失效占用。
- **游戏节点租约**在 Redis。Online 首次发放租约时固定 NodeID 的房号，并保存当前实例 ID 和 30 秒租约。房号归属跨租约到期和进程换代保留。可信启动方确认旧进程退出后，可带旧实例 ID 原子换代，旧占用随即失效。旧实例退出未确认时，新实例在租约期满后可取得租约。
- **房间分配**在 Redis。房号全局唯一，首次开房绑定所属游戏及接客 `NodeID`。切换时核对目标的已登记房号、房间归属、修订号和预检实例，再原子写入接客节点和最近一次切换记录。记录包含前后实例、操作者、切换时间和可选的排空确认时间。已有有效占用保留原节点和实例，原节点可以继续续约。

Online 的 [默认房间配置](../nodes/online/README.md#默认房间)只为省略房号的房间申请选定房间。Online 重启沿用 Redis 中的占用、租约和房间分配。Redis 访问有 500 毫秒预算，存储失败时返回错误，内存位置命令继续独立处理。

Online 不保存座位、牌局状态或占用历史。命令的参数和返回值见 [Online RPC](PROTOCOL.md#23-online-登录与房间准入)。

Online 的[滚服控制台](../nodes/online/README.md#滚服控制台)通过 GSR HTTPIngress 调用独立运维 Service。运维 Service 按游戏和房间号查询房间分配，通过候选节点的[公共 `room` 入口](PROTOCOL.md#游戏节点房间运维)查询进度和预检目标。地鼠另外显示待确认命中与保留占用。节点失联且欠缺排空确认时标记为状态未确认。

### 4.1 同房间滚服

斗地主从预检到旧节点退出的完整代码走查见[同房滚服设计与调用链](ROOM-ROLLOUT.md)。

配置按游戏、房间和候选节点组织。一个游戏可有多间房，同一 NodeID 只属于一间房。`room_admin.rooms` 每条登记一间房，`nodes` 列出候选节点，实际接客节点由 Online 的房间分配决定。

同一房间通常由一个节点接客。滚服期间，旧节点和新节点共用房号，使用不同 NodeID，各自续约。NodeID 用于 Cluster 寻址，实例 ID 区分同一 NodeID 启动的不同进程。

1. **预检并切换。** 新节点启动后待命。运维预检目标房间和接客就绪状态，再携目标实例 ID 和当前修订号调用 Online。Online 原子更新接客节点与切换记录。
2. **分流新旧玩家。** 新占用分配给新节点。原占用仍有效时保留原节点和实例，Access 按原占用尝试恢复座位。
3. **旧实例排空。** 游戏的房间服务通过 [gamenode.Room](../common/gamenode/room.go) 观察房间分配。待排空记录中的 NodeID 和实例 ID 都匹配时，即使进程错过自己的接客分配，也会进入排空。各游戏按自身规则清理桌、占用和待结算记录，再以本次修订号调用 `ConfirmRoomDrain` 并退出。确认结果未知时沿用原修订号重试。

同房滚服逐次执行。上一轮旧实例租约仍有效且未确认排空时，Online 拒绝再次切换，保留当前分配和记录。旧实例确认排空或失去租约后可继续切换。排空完成时间只由原实例确认。

两个牌类目录使用 [table.LiveTables](../common/table/live.go) 统计等待、进行中、待结算和清理中的桌。已撤销座位路由、仍在清理的桌继续计数。牌桌在确认清理前异常退出时，排空状态保留为未确认。

同一 NodeID 重启时从空桌开始，恢复本节点已经持久化的待结算请求。计划换回旧 NodeID 时，等旧进程确认排空并退出，再启动该 NodeID 的新实例，按最新修订号切换。操作见[滚服控制台](../nodes/online/README.md#滚服控制台)。

## 5. 地鼠：即时玩法与后台入账

### 5.1 规则与状态归属

一桌最多 3 人、9 个洞，有人即可玩、空位可补、随时退出，没有固定局长。每秒生成一个目标，有效 2 秒；每锤扣 100，返 0 或 198 的概率各为 50%，规则版本 `demo-99-v1`，期望返还为 99%。目标是否可命中以服务端截止时间为准，Timer 迟到不延长有效期。

| Service / 私有组件 | 独占状态与职责 |
| --- | --- |
| 房间服务（`mole-entry`） | 核对 Online 身份和游戏占用，协调入桌及占用释放；仅在缺余额时查询结算读池，不持有桌内成员或账务状态 |
| MoleService（`mole`） | 唯一内存状态 owner：桌、成员、用户到桌的索引、刷新顺序、内存余额与待扣、归批缓冲、在途批次及确认统计 |
| moleTable / attackGame | MoleService 私有对象：每桌三人座位、当前连接、目标与有限请求记录；无独立邮箱或生命周期 |
| moleAccounting | MoleService 私有组件：确认余额/版本、待确认扣返、显示修订号、幂等记录和归批规则；不拥有成员归属 |
| MoleSubmissionService（`mole-submission`） | 独占 Redis 检查点、原批次及回执，负责持久化、结算 Call、恢复和重试 |

房间服务和 MoleService 为公开固定入口，契约分别生成到 `moleentry`、`mole`；Submission、Pulse 为私有 Service。地鼠桌使用 [table.ID](../common/table/id.go)，Hit 和 Snapshot 将 `table_id` 随参数传给固定的 MoleService。桌、成员和账户都在同一 owner 内修改，不存在预留座位、缓存归属 Membership 或入场补偿队列。

组装见 [MainService](../nodes/mole/main_service.go)，桌对象见 [moleTable](../nodes/mole/moletable.go)，规则见 [attackGame](../nodes/mole/attackgame.go)，内存账见 [moleAccounting](../nodes/mole/moleaccounting.go)。统计池累计唯一已入账的锤数、扣除、返还与净留存，不计等待或拒绝操作，不影响概率，也不是可支出钱包。

地鼠在同一主机上以固定的 `log_directory` 持有进程锁，实例记录与锁文件随目录保留至下次启动。旧进程退出后，新进程凭该锁和旧实例 ID 向 Online 立即接管同一 NodeID。取得租约后从空桌启动，Submission 先恢复已保存的待批次和确认统计，再开放入桌。

MainService 用 GSR After 每 10 秒续约。玩法和 Submission 各自检查本地截止时间，按发起续约时刻和回包租期计算，提前 5 秒停止接纳消息。续约出错沿用原截止时间，Online 明确拒绝续约或本地截止时发起停服。新进程没有旧实例退出依据时，旧租约有效期间启动会失败，可在租约到期后重启。

### 5.2 进入与即时命中

Agent 调用 `moleentry.MoleEnterGameCommand`。房间服务核对 Online 的当前登录和 `ClaimID`，再本地 Call `moleJoinTableCommand`。已有账户直接使用当前内存账。缺账户和余额种子时，MoleService 返回 `mole.balance_required`，此时还未创建桌、成员或账户。房间服务仅对此错误调用 `settlementread.GetBalanceCommand`，再携确认余额重试一次。

Enter 在同一回调内完成选桌、入座、缺失账户初始化和快照生成，中途不等待消息、Redis 或 SQL。已有账户始终忽略外部余额种子，不能覆盖待确认扣返。MoleService 按实际人数维护一人桌、两人桌两个可补位集合，入场先补两人桌、再补一人桌，同人数任选；满桌不参与选桌。入座、离开时在同一回调更新这些派生索引，空桌直接回收。每桌最多三人；相同用户重进保留原桌和座位，更新登录与接入位置。用户到桌的索引与桌内成员一起更新，只有实际成员占座。

入桌 Call 超时，结果可能已经生效。重登时，地鼠按原 `ClaimID` 恢复仍在的座位。若确认原座位已经移除且无待释放占用，房间服务核对原占用后返回 `mole.original_table_gone`。Access 按账号占用中的实际节点调用房间服务和 MoleService，命中与快照携带桌 ID，MoleService 核对登录身份。

主动离桌和断线清理均通过 `moleentry.MoleLeaveGameCommand`。MoleService 移除身份匹配的成员，空桌立即回收。没有待入账命中时，房间服务在离桌流程内按原 `ClaimID` 条件释放占用。有待入账命中时，玩家已经离桌，MoleService 保留该账号的原占用，避免后续入桌读到结算前的余额。最后一个命中确认后，MoleService 把可释放的原占用分批交给房间服务，收到释放确认才删除本地记录。同步释放失败可用原 `ClaimID` 重试。

即时命中不等待 Redis、MySQL 或其他 Service：

```mermaid
sequenceDiagram
    participant A as access Agent
    participant M as MoleService
    participant G as 私有桌与内存账
    A->>M: Call：UserID、LoginID、逻辑桌、命中目标
    M->>G: 普通函数：校验目标、固定 HitID、内存扣返
    G-->>M: 完整内存结果与余额修订
    M-->>A: accepted，继续玩法
```

桌规则检查 ActionID、SpawnSeq、洞位、有效期及占用，生成 HitID 并固定抽奖一次；同目标只接纳一锤。相同身份和内容返回原记录，改目标或洞位报冲突。明确的内存拒绝释放仍有效的目标；跨节点 Call 结果未知不能换 ID 或重抽。规则记录与内存幂等记录均有上限，不承诺保存永久逐锤历史。

内存账按完整 Debit 检查可用额：显示余额 = 确认余额 + 所有待确认操作的净变化；可用额 = max（确认余额 − 所有待确认 Debit，0）。未确认奖励可显示，但不能支付下一锤。

### 5.3 批次提交与余额校正

MoleService 每 100ms 归批，达到数量或字节阈值时提前提交；每批最多 500 项、256KiB，全局最多 4,096 项待确认操作。只有一个在途批次，缓冲发送未接纳时保留操作，不撤销已经返回的内存奖励。

后台链路按原批次完成持久化、入账和交付：

```mermaid
%%{init: {"theme":"neutral","sequence":{"mirrorActors":false}}}%%
sequenceDiagram
    participant A as MoleService
    participant S as Submission
    participant R as Redis
    participant C as settlement-write
    A->>S: Send：原批次
    S->>R: savePendingBatch
    S->>C: Call SettleBatchCommand
    C-->>S: 返回完整回执或错误
    S->>R: completeBatch
    S-->>A: Send：完整回执
```

[Submission](../nodes/mole/molesubmissionservice.go) 的三个动作是 `restoreCheckpoint`、`submitBatch`、`completeBatch`。保存原批次成功后，Call 结算写池并直接校验返回的完整回执。等待仅占用 Submission，MoleService 继续处理各桌命中。收到有效回执后，先更新 Redis 确认统计、序号并清除待批次，再通知 MoleService；Redis 确认或本地通知失败时保留内存回执，只重试完成与交付，不重复调用结算。恢复批次只交付已确认统计，完成初始化后才开放新记账。

MoleService 的 `handleSettlementReceipt → accounting.applyReceipt` 更新较新确认余额、释放本批待扣并保留后续操作，再重算显示余额。确认基线降低而后续批次仍待确认时，显示余额最低为 0，后续待操作继续按原 ID 等待回执。显示有差异时，MoleService 发送带桌 ID 的绝对余额校正，Agent 核对当前登录和桌号后转发。校正不复活目标、不修改已完成命中、不反向冲账。

### 5.4 检查点与故障边界

[Redis 检查点](../nodes/mole/molesubmissionservice_redis.go) 用一个版本 3 的值保存确认统计、最后序号/批次及至多一个 pending。Lua CAS 整体替换，不在 Lua 中计算金额；已完成的原批次重复处理不累计统计，跨批旧操作按 `origin_batch` 排除重复累计。检查点无 TTL，缺失时必须显式 `-init-accounting`，损坏或旧格式拒绝开放记账；不支持两个活跃 mole 共用同一个 key。

- 未保存 Redis 的内存命中可能在崩溃时丢失；已保存批次按原 ID、顺序和金额恢复，不查询后再抽奖或重新生成请求。
- Redis 等待最多 500ms；结算 Call 的总等待范围见[调用与超时](#72-调用与超时)。超时、满邮箱、临时错误或非法回执保留原请求，按 100ms～2s 退避重试，不逐笔查账。业务确定性错误，以及 GSR 的 `runtime.unknown_command`、`runtime.invalid_command_arguments` 接线错误，保留原批次并暂停新记账；修复后重启，按原请求恢复。
- Leave 不取消已接纳账务；用户已离开且没有待结算操作时直接删除账户，否则等回执完成再释放。实际成员和缓存账户各有 100,000 上限，每桌请求记录上限 1,024，已完成记账记录上限 4,096。
- 私有 [molePulse](../nodes/mole/molepulse.go) 用 GSR After 每 100ms 唤醒 MoleService，Tick 先归批账务，再推进到期刷新，目标邮箱满只跳过本次，不切断后续周期。Submission 等待、超时和重试不占用内存玩法 owner。
- [刷新调度](../nodes/mole/molespawn.go) 使用 owner 私有 FIFO 队列：所有桌周期固定为 1 秒，建桌追加到尾部，刷新后按当前时间安排下一秒并移到尾部，因此只检查队首就能找到最早到期桌；空桌回收时一起移除。每批最多刷新 128 桌，并在完成单桌后检查 2ms 软预算；超过预算不抢占当前桌。剩余到期工作由 GSR Send 给自身的 `moleRefreshCommand` 续批，最多一条在途；续批仅接受自身来源，消息排在已有请求之后。未接纳时不保留在途标记，由下次 Pulse 补做。刷新不追补错过的秒数，旧目标仍按原截止时间失效。
- Submission 退出暂停新记账；MoleService 退出使宿主返回失败。桌是普通对象，不再有桌间独立邮箱或 panic 隔离；MoleService 回调只做有界内存工作和非阻塞发送，不直接调用外部存储。当前单 owner 吞吐需要实测，不能直接用共享同一状态的 Service 池增加并行。

### 5.5 地鼠排空

地鼠沿用[同房滚服规则](#41-同房间滚服)。各节点独立恢复 Redis 检查点，恢复完成后才通过目标预检。 [检查点初始化](../README.md#4-初始化地鼠检查点仅地鼠需要)

旧节点排空时，MoleService 停止接收入桌和命中请求，并停止刷新目标。旧节点继续用原批次结算已接纳的命中，期间保留原占用。所有批次确认后，剩余在线座位分批移除，房间服务条件释放占用。原批次和占用均清理后才确认排空。临时故障沿用原请求重试，待处理业务错误沿用检查点的暂停规则。

排空适用于计划内切换。进程崩溃仍沿用[检查点与租约边界](#54-检查点与故障边界)，未持久化的内存命中和离桌状态随进程丢失。

## 6. 斗地主：牌桌与局末结算

### 6.1 凑桌、规则与可见性

[房间服务](../nodes/landlord/roomservice.go) 只管理桌预留、人数和用户路由。目录与麻将共用 [common/table](../common/table/directory.go)，占位人数包含有效预留；优先补两人桌、再补一人桌，空闲桌最后选择，同占位数任选。封桌和满桌不参与补位。无人叫地主回到等待阶段后，释放座位会把本桌重新放进选桌索引。正常结算后的桌继续封闭，离席玩家的座位照常回收。目录在同一回调内更新占位与索引。客户端不指定桌号。每桌一个 [AttackService](../nodes/landlord/attackservice.go)，具名组合私有 `attackGame` 和 `roundSettlement`，由本桌串行修改，不增加规则 Service 或共享游戏基类。

斗地主首次入座与恢复共用一个 Join，牌桌都要核对 Online 占用。恢复时目录只定位原桌，牌桌再确认真实座位。占用 ID 随座保留，重登替换登录和推送地址。

目录契约 `landlord` 导出 Access 调用的 Resolve 和 Discard，牌桌命令使用 `landlordattack` 契约。目录在 Handler 中核对本地桌服务的来源，节点内协作引用源常量。恢复实例复用牌桌实现，但不注册远程名称；私有 `landlordPulse` 的计时命令不生成共享契约。牌桌 Tick 即使有共享编号，也继续拒绝远程来源。

Resolve 返回 `table_id`、`service_name` 和本次进入的 Membership，预留固定有效 30 秒；再次 Resolve 更新当前预留和期限，不重复增加人数。目录只为尚未确认入座的成员保存期限，真实成员仍由牌桌拥有。Join 核对 Online、当前 Membership 及期限，过期预留不能用于迟到 Join。

牌桌由 Pulse 唤醒后，通过本地 `reconcileReservationsCommand` 报送三人的身份值快照。实际成员与当前预留一致时，目录解除期限，即使 Call 回执丢失也仍生效。到期且未入座时条件释放。新登录未完成且到期时，目录恢复实际成员的原路由，保留原手牌和待结算身份。目录只检查当前桌的待预留，不反向 Call 牌桌。恢复服务不参与入座预留核对。

斗地主沿用[公共桌协议](PROTOCOL.md#13-公共桌协议)，牌桌通过 [common/table](../common/table/seat.go) 查找玩家原座及空位。

[attackGame](../nodes/landlord/attackgame.go) 用一个 phase 表示 `waiting → calling → robbing → playing → finished`，规则如下：

1. 三人入座且全部准备后洗牌，每人 17 张，另留 3 张底牌；随机选择首叫者。发牌后等待 3 秒，再由服务器开放叫地主。首个叫地主者成为候选，不叫者本次不再参与抢地主；有资格玩家依次抢，有人抢后首叫者可最终抢回。无其他候选时可直接确定地主，跳过后续询问。
2. 三人都不叫最多重发两次；第三次仍不叫，清空手牌并回到 waiting，不产生资金变化。重发不重置 Turn。
3. 确定地主后公开底牌并加入地主手牌，由地主领出；首次领出和两家不出后的重新领出前等待 0.5 秒，再由服务器开放操作。叫/抢各 10 秒，超时默认否；出牌 20 秒，超时进入托管，随后领出最小单张或跟牌不出。两家不出后，上一出牌者重新领出。
4. 校验当前 LoginID、阶段、Turn、截止时间、持有的具体牌及牌型大小。普通牌型包括顺子、连对、飞机及带牌、四带二、炸弹和王炸等，见 [cards.go](../nodes/landlord/cards.go)。快照只返回本人手牌、他人余牌数及公开牌面；底牌在确定地主后才公开。
5. 玩家可开启或取消托管；托管叫抢在下一次 Tick 默认否，托管出牌至少等待 0.5 秒。托管中拒绝本人手动叫抢和出牌，取消后恢复未过期的原截止时间，已过期则重新计时。重发牌清除在线玩家的托管，离线玩家继续托管。所有时间由服务器判定，玩家操作与自动操作在同一牌桌串行执行。
6. 局中离开时保留手牌和结算身份，清除本连接的推送地址并立即开启托管。重登 Join 更新路由、恢复原座并自动解除托管。同一连接重复 Join 沿用当前托管状态。座位回收时机见[重试、清理与恢复](#63-重试清理与恢复)。

Ready 查询钱包通过后，在当前回调的局部 `attackGame` 值上更新准备状态；若三人已准备，则先洗牌并向目录 Send 封桌，再发牌、进入 calling，最后更新本桌状态。钱包调用、洗牌或封桌发送失败均保留原桌状态，调用方可重试；其余玩家已成功确认的 Ready 不受影响。封桌 Send 成功只表示消息已接纳；进入 calling 后再收到 Ready 返回 busy，不重复封桌或发牌。

### 6.2 银子规则与结算时机

底分为 10，初次叫地主不翻倍，每次抢地主、炸弹/王炸各翻倍。当前不计算春天、明牌、个人加倍或手续费。设统一倍率为 M：地主胜时地主 Credit=20M、两农民各 Debit=10M；地主负时反向。规则校验倍率和金额上限，三人净变化合计为零。

牌桌按业务动作发送座位、准备、发牌、叫抢、出牌、托管、轮次开放与结算事件；操作本人和其他玩家使用相同的事件路径。发牌和结算按玩家生成私有字段。每桌维护事件序号，场景快照携带当前序号；场景和涉及计时的事件携带服务器采样时间及对应时间点，客户端在缺口或等待超时时查询场景，详细字段与恢复约定见[斗地主协议](PROTOCOL.md#15-斗地主协议)。

准备时调用 `settlementread.GetBalanceCommand` 查询钱包，至少 20 银子才可准备；这是准入预判，不冻结账户。局末提交一次三人结算。每位输家最多扣到 0，赢家均分实际扣款，余数按 UserID 从大到小分配。客户端显示回执中的实际扣返和确认余额。

确定胜负的当前回调先广播出牌事件，再按以下顺序执行：

```text
prepareOperation：固定本局 OperationID 与三人金额
  → submit：保存 Redis 待请求，Call settlementwrite.SettleEqualGroupCommand
  → applyReceipt：校验返回的原 ID、实际扣返和三人余额，确认本桌财务终态
  → pushSettlement：向三人的当前连接发送各自结算事件
  → deletePendingSettlement：删除 Redis 待记录
```

[roundSettlement](../nodes/landlord/roundsettlement.go) 用 `operation *landlordOperation` 保存固定请求及确认结果，`snapshotFor` 组装本人实际扣返、状态、余额与版本；pending 的实际扣返为 0；[landlordJournal](../nodes/landlord/landlordjournal.go) 只持久化请求字段。最后一手先发起出牌事件，在同一回调尝试保存并 Call 结算，然后返回出牌成功确认；取得合法回执后发送各自结算事件，不伪造 pending 的财务结果。保存或结算暂时失败不撤销已接受的出牌，主动查询场景仍可能看到未确认状态。最后一手的响应时间包含这次结算等待，外层超时时结果可能未知。

### 6.3 重试、清理与恢复

- 本桌直接 Call 写池，等待只占用本桌，其他桌继续工作。保存/删除 Redis 各等待最多 250ms；access 的外层 Call 等待 3 秒，包含本桌排队及处理时间。结算 Call 的总等待范围见[调用与超时](#72-调用与超时)。
- 超时、满邮箱、临时 Redis/远端错误或坏回执保留原请求，从本次等待结束后至少退避 1 秒再重提。原始 OperationID 和金额不变，Call 超时不表示未入账；保存失败时不调用结算。
- 保存时请求无效或同 ID 内容冲突、Call 返回非临时 Domain 错误，或命令不存在/参数不匹配时，设置本桌 `fault` 停止自动提交，保留内存原请求及已有 Redis 记录，不覆盖冲突记录、不伪造财务终态。先核查并修复问题；已保存请求可在重启时按原 ID 恢复，仅存在内存中的请求不能靠 Redis 恢复。坏回执只代表结果未确认，不进入此暂停分支。
- 有效回执只确认当前操作的完整终态，确认后不重复调用结算。发起推送后就清理 Redis，不等待客户端确认收到；推送失败不撤销入账。删除失败只保留清理标记，从本次等待结束后至少退避 1 秒再清理；等待期间的 Tick 不访问 Redis，也不重新调用结算。
- Leave 的 true 表示本桌已接纳离开：先清推送地址，waiting 时同时取消 Ready；目录回收可能尚未完成。进行中或仍有待确认结算时保留三人身份；waiting 或结算已确认时，通过本地 Call 请求目录释放成员，确认无同桌新预留后才移除座位。释放失败不撤销已接纳的离开，保留原 LoginID/Membership 供后续回收，不覆盖新成员。
- 对携占用 ID 的座位，回收先撤销目录路由，再向 Online 条件释放占用；未确认释放时留在本桌等重试。仅恢复请求确认原桌或实际座位不存在时也能条件释放原占用，不会自动改去新桌。
- Pulse 或 Join 回收时，每实际移除一名成员即向剩余在线玩家发送离座事件；部分成功后失败仍保留已完成事件及原错误。未移除成员、新预留阻止回收、空转 Tick 或纯 Redis 清理不额外发送离座事件。Send 接纳不保证送达，客户端可恢复场景。
- 每桌私有 [landlordPulse](../nodes/landlord/landlordpulse.go) 通过 GSR After 每 250ms 唤醒本桌，处理超时、重提和清理。目录释放每次最多等待 1 秒，失败后用 `releaseRetryAt` 从等待结束至少退避 1 秒再补做；已离开状态由空推送地址判断。waiting 的 Join 会立即核对待回收座位，不受后台退避阻挡，避免目录已放位而桌仍占满。
- 预留核对最多等待 1 秒，无论成功或失败，均用 `reservationCheckAt` 从本次等待结束至少间隔 1 秒再检查；目录不可用时保留原状态。即使无人入座，牌桌仍继续核对；只有目录确认没有成员或有效预留、桌内无人且无待结算/Redis 清理任务时才退出。最后一个实际成员离开也沿用此边界，空桌不会提前终止其他人的有效预留。
- 启动时加载 Redis 待请求，为各请求创建恢复专用 AttackService；不发布可加入桌名，也不向旧连接广播，确认并清理后退出。只恢复已保存的局末账务，不恢复进行中手牌。清理前崩溃会再次按原 ID 幂等补交。

### 6.4 斗地主牌桌排空

按[同房滚服规则](#41-同房间滚服)切走后，旧节点已开局的叫抢、出牌、托管和重登沿用原桌。最后一人准备时目录再次核对房间分配，旧桌拒绝开新局。等待桌和已确认结算的桌释放原占用并发送离座事件，玩家可用原连接在同房重新匹配。

全部牌桌确认清理并退出，且本节点按 `redis_key:NodeID` 隔离的待结算记录清空后，才确认排空。结算或清理暂时失败时继续续约和重试。牌桌进度也可通过 `-node-status` 查询。 [斗地主节点运行说明](../nodes/landlord/README.md#同房滚服)

## 7. Settlement：并行执行与权威账务

### 7.1 入口与执行边界

[MainService](../nodes/settlement/main_service.go) 用 `CreateServicePool` 创建写、读两个池，再开放 Cluster；组装完成后退出，业务 Service 继续运行。

| 入口 | 调用方式与用途 |
| --- | --- |
| `settlement-write` | Call 写入并直接返回回执或错误。地鼠提交批次，斗地主提交三人扣返，定海麻将提交手续费和付款明细 |
| `settlement-read` | 独立读池；Call 查询钱包、批次或参与者操作；游戏准入及受控核查使用，不逐锤、逐局追加查账 |

**池化的作用是让多个独立 Service 同时处理不同结算请求。** 每个 [settlementWriteService](../nodes/settlement/settlementwriteservice.go) 仍串行执行自己的邮箱；某个写或读成员等待慢 SQL 时，其他成员可以继续处理。调用方始终 Call 同一个池名，不需要自行分配执行者或接收异步回调。单个调用方连续同步 Call 仍是逐笔等待，不会因为目标池化就自动并发。

演示配置为 12 个写成员、2 个读成员，每成员邮箱容量 64。两池共享宿主创建的 `sql.DB`，最多 10 个 MySQL 连接。成员各自执行，读写请求都可能等待数据库连接。每次写结算独立开启事务。 [settlement YAML](../configs/settlement-01.yaml) · [混合读写样本](#92-并行与容量取舍)

写、读成员分别只注册各自命令，池名由 MainService 统一注册。GSR 在对应池内轮询选择一次成员，选中邮箱满返回 `ErrMailboxFull`，不扫描其他成员。池不保证跨成员顺序；同一钱包由行锁和幂等记录保护，业务顺序由调用方维护。成员退出后不自动重建。mole、landlord 通过 `settlement_node` 选择结算节点，dhmj 固定调用 `settlement`。多结算节点共用权威库，不自动发现或切换。

写、读命令分别在对应 Service 源文件维护并生成两份共享契约。调用方引用池的逻辑名称和命令，不感知池成员数量或 ID；契约维护规则见 [Service 命令与共享契约](GO-CODE-STYLE.md#331-service-命令与共享契约)。

### 7.2 调用与超时

写入统一经过以下路径。命令、参数和回执见[通用银子结算接口](PROTOCOL.md#28-通用银子结算接口)。

```text
Cluster.Call → GSR 选择池成员 → 邮箱排队
  → Handler 校验请求 → MySQL 事务 → 返回完整回执
```

| 计时器 | 当前时长 | 计时范围 |
| --- | --- | --- |
| 地鼠 Submission 的结算写 Call | 3 秒 | 从发起 Call 到收到结果，包含网络、结算邮箱排队、取数据库连接、SQL 和回传 |
| 斗地主、定海麻将的结算写 Call | 2 秒 | 同上，局末等待只占用当前牌桌 |
| 游戏读余额的 Call | 地鼠 500 毫秒，斗地主 1 秒，定海麻将 2 秒 | 地鼠在内存账缺失时初始化余额。斗地主和麻将准备时查准入余额 |
| 读写 Handler 的 SQL context | 2 秒 | Handler 校验后开始，覆盖获取数据库连接、SQL 与写事务提交 |

**SQL 耗时包含在 Call 总等待时间里，两个超时不相加。** SQL 使用独立的 `context.Background()` 创建超时，不继承调用方剩余时间。例如先排队 1.5 秒、再执行 SQL 2 秒，地鼠调用方在第 3 秒超时，结算服仍可能继续并提交成功。斗地主、定海麻将的 Call 与 SQL 都为 2 秒，Call 也可能因排队、网络和回传耗时而先超时。

调用方写入和清理 Redis 待记录各有独立预算。地鼠由 Submission 等待写回执，MoleService 继续处理命中。斗地主和定海麻将由本桌等待，其他桌继续运行。写入结果未知时，游戏保留 Redis 待请求，按原 ID 和内容退避重试。拿到有效回执后只完成交付与清理。各游戏的具体处理见[地鼠](#54-检查点与故障边界)、[斗地主](#63-重试清理与恢复)和[定海麻将](#10-定海麻将随机房与局末结算)。

### 7.3 事务与幂等

结算服只按非负 Debit/Credit 校验并入账，不判断概率、牌型或输赢；业务明细随请求保存，地鼠统计池归 mole。

[事务实现](../nodes/settlement/settlementstore.go) 为每批开启一个 MySQL 事务：

1. 核对已有 BatchID、OperationID；同 ID 同内容复用原结果，不同内容报冲突。按 UserID 排序，使用 `FOR UPDATE NOWAIT` 锁钱包，锁冲突返回可重试错误。
2. 按请求顺序检查并计算余额、版本。Single 是一笔单人操作；Batch 中各笔单人操作分别判定；Group 按事务内余额独立封顶，返回实际扣返。带手续费的付款明细结算在同一事务内先扣手续费，再按剩余余额计算输赢。具体分配与限制见 [Group 协议](PROTOCOL.md#28-通用银子结算接口)。
3. 同事务保存钱包、操作索引、请求明细和完整回执，Commit 成功才返回。SQL 或提交错误不当作业务拒绝；Call 成功后仍须检查回执中各项 `committed/rejected`。

OperationID 是全局财务身份，BatchID 是提交身份；Single/Group 派生稳定 BatchID。规范请求作 SHA-256 摘要，跨批次重复操作保留原终态及 `origin_batch`，不重复扣返；幂等记录不自动过期。需要 MySQL 8.0+ / InnoDB，结算服不保存持久待执行队列，未完成请求由游戏负责恢复。

### 7.4 持久化表与初始化

| 表 | 当前用途 |
| --- | --- |
| `silver_balances` | UserID、amount、version，唯一持久钱包 |
| `settlement_operations` | 全局 OperationID、摘要、原批次及位置、business/status、扣返汇总；单人入口记录请求汇总，Group 记录实际汇总 |
| `settlement_batches` | BatchID、摘要、规范请求 JSON 和完整回执 JSON |

[schema.sql](../nodes/settlement/schema.sql) 由管理员初始化专用库，节点启动不自动迁移。普通结算不创建钱包，缺失时报 wallet_not_found。`-init-wallet UserID -silver Amount` 是独立管理入口，以固定 `wallet-init-{UserID}` 操作完成初始化；同金额重复执行返回原结果，不同金额或缺失初始化凭据时拒绝覆盖。账号创建不自动创建钱包。

## 8. 持久化与故障边界汇总

| 数据 | owner 与持久化 | 故障后的实际行为 |
| --- | --- | --- |
| 账号 | login / MySQL | Token 校验不查询账号 SQL；密码认证受账号库可用性影响 |
| Token | login / Redis 摘要记录与 TTL | Redis 保留时可跨 login 重启校验；丢失后重新认证 |
| 在线位置 | online / 内存 | 重启清空，通过显式登录重建 |
| 地鼠桌、目标、座位与未保存命中 | mole / 内存 | 进程崩溃不恢复；已保存账务另行补交 |
| 地鼠检查点 | Submission / Redis | 恢复原批次与确认统计，不恢复原地鼠桌 |
| 斗地主、定海麻将场景及个人结算结果 | 本桌 AttackService / 内存 | 原桌和座位仍保留时，玩家可重登取快照。游戏节点重启后，旧桌、手牌和原桌快照一并丢失 |
| 斗地主、定海麻将待结算请求 | 本桌 / 各游戏独立 Redis Hash | 游戏节点重启后按原 ID 补交，确认后删除。补交仅完成入账和待记录清理，旧局个人推送与客户端查询无恢复入口 |
| 钱包与幂等终态 | settlement / MySQL | 跨执行者、节点和重试复用原财务结果 |

Redis 与 MySQL 之间没有跨库事务。恢复依赖 Redis 中已经保存的请求，不能弥补尚未保存的内存数据或存储丢失；游戏 Redis 需按部署要求持久化、备份并避免驱逐待请求。业务进程的重启由外部管理，当前代码没有自动拉起或全局恢复协调器。

## 9. 验证依据与设计取舍

### 9.1 行为覆盖入口

下表是当前测试代码的职责索引，不是本次文档整理重新运行的验收报告。执行条件与命令统一见 [README 开发与验证](../README.md#开发与验证)。

| 设计边界 | 对应测试 |
| --- | --- |
| 认证不等于登录、失败回包后关闭 | [agent_auth_test.go](../nodes/access/agent_auth_test.go)、[tokenservice_test.go](../nodes/login/tokenservice_test.go)、[token_redis_test.go](../nodes/login/token_redis_test.go) |
| 游戏回包校验、离开确认、失败后的请求封闭与路由清理 | [component_test.go](../nodes/access/component_test.go)、[agent_failure_test.go](../nodes/access/agent_failure_test.go) |
| Online 条件替换/解绑、TCP 与重启空目录 | [onlineservice_test.go](../nodes/online/onlineservice_test.go)、[Cluster 用例](../nodes/online/onlineservice_cluster_test.go) |
| Online 房号与节点归属、实例租约、同游戏跨房占用、切换隔离与排空 | [控制台配置与预检](../nodes/online/room_admin_test.go)、[占用与租约](../nodes/online/gameclaims_test.go)、[房间切换与排空](../nodes/online/gamerooms_test.go) |
| 地鼠原子入场、登录隔离与未知结果重试 | [进入协作用例](../nodes/mole/roomservice_cluster_test.go)、[失败与超时用例](../nodes/mole/roomservice_atomic_test.go) |
| 地鼠原子入场、内存余额、回执、重试与检查点恢复 | [入场与离开用例](../nodes/mole/moleservice_test.go)、[Accounting 用例](../nodes/mole/moleaccounting_test.go)、[检查点用例](../nodes/mole/molesubmissionservice_redis_test.go)、[余额协作用例](../nodes/mole/moleaccounting_cluster_test.go)、[提交恢复用例](../nodes/mole/molesubmissionservice_cluster_test.go) |
| 地鼠单 owner 的周期刷新与业务请求混合容量样本 | [显式启用的负载测试](../nodes/mole/moleservice_load_test.go) |
| 地鼠新玩家走新节点，旧命中入账后原玩家以确认余额换桌 | [双节点进程验收](../nodes/access/access_mole_rolling_test.go) |
| 斗地主成员回收、重登隔离、Join 核对与慢目录退避 | [成员回收用例](../nodes/landlord/attackservice_test.go)、[牌桌通信及 Pulse 用例](../nodes/landlord/attackservice_cluster_test.go) |
| 斗地主未入座预留到期、空桌退出及超时已入座保护 | [期限规则用例](../nodes/landlord/landlordreservation_test.go)、[真实 TCP 与 Pulse 用例](../nodes/landlord/landlordreservation_cluster_test.go) |
| 斗地主同房滚服、新桌分配、跨房时恢复原座、待结算排空及释放后换房 | [真实进程验收](../nodes/access/access_landlord_rolling_test.go) |
| 斗地主规则、Call 终态、超时隔离、原请求重试、暂停与清理 | [attackgame_test.go](../nodes/landlord/attackgame_test.go)、[roundsettlement_test.go](../nodes/landlord/roundsettlement_test.go)、[Journal 故障用例](../nodes/landlord/landlordjournal_test.go)、[Call 集成用例](../nodes/landlord/roundsettlement_cluster_test.go) |
| 定海麻将等待区、牌桌事件、离线托管至终局和空桌回收 | [四人凑桌与重连](../nodes/dhmj/roomservice_cluster_test.go)、[牌桌事件用例](../nodes/dhmj/roundevents_test.go)、[离线托管与空桌回收](../nodes/dhmj/table_reclaim_test.go) |
| 定海麻将 CLI 事件恢复与四人实际结算 | [客户端恢复用例](../typeclient/src/dhmj.test.ts)、[四人进程验收](../nodes/access/access_dhmj_cli_test.go) |
| 定海麻将运行时重启后，从真实 Redis 读取原请求，向模拟结算服务原样补交并清理待记录 | [麻将启动恢复用例](../nodes/dhmj/roundsettlement_test.go) |
| 结算服停机时保留原麻将占用，跨游戏请求提示回原桌。四人可离线托管至终局。恢复后核对原请求唯一入账、四人钱包及 Redis 清理，确认离桌后可切入地鼠 | [结算服停机进程验收](../nodes/access/access_dhmj_recovery_test.go) |
| 定海麻将同名换代后补交原结算。再次停机后等待租约到期，原连接可直接切入地鼠，公共快照随之切到新桌 | [续约与牌桌检查](../nodes/dhmj/lease_test.go)、[换代与自然到期进程验收](../nodes/access/access_dhmj_recovery_test.go) |
| 定海麻将同房切换、原桌重登、结算故障和回看后的排空 | [双节点进程验收](../nodes/access/access_dhmj_rolling_test.go) |
| 事务、全局幂等、锁冲突与读写 Call 池并行 | [SQL 用例](../nodes/settlement/settlement_mysql_test.go)、[Call 池用例](../nodes/settlement/settlement_cluster_test.go)、[真实并发用例](../nodes/settlement/settlement_concurrency_live_test.go) |
| 真实客户端、跨接入、结算中断和已保存请求恢复，含斗地主全员离线托管至入账 | [地鼠进程用例](../nodes/access/access_process_test.go)、[跨接入用例](../nodes/access/access_reconnect_test.go)、[斗地主托管与恢复](../nodes/access/access_landlord_recovery_test.go)、[结算恢复用例](../nodes/access/access_settlement_test.go) |

### 9.2 并行与容量取舍

地鼠采用一个在途批次，减少提交顺序和检查点协调；单个 mole 来源不会同时占满所有结算执行者。结算并行用于不同来源和牌局，执行者与数据库连接数需要配套；单批越大，吞吐和等待延迟的取舍也越明显，因此地鼠按周期/阈值提交，不为凑满 500 项额外等待。

[地鼠单 owner 样本](../nodes/mole/moleservice_load_test.go) 预装 1,200、12,000 名成员，每三人一桌；分别模拟每 100ms 约十分之一的桌到期的错峰刷新，以及所有桌同时到期的集中刷新，每档持续 5 秒。4 个独立调用来源每 20ms 先查询快照，有可用目标再提交一锤，总输入上限约 400 RPC/s。全部使用真实 GSR 邮箱、发布版 ValueCodec 和本机 TCP；两个接入替身各用一个 Service 计数，不模拟逐连接 Agent、Gate 或慢客户端；只在当前验证规模内使用该简化模型。固定账务在途标记，仅保留本档最多 1,000 锤的内存账务，隔离 Submission、Redis 和 SQL；结束时核对成员索引及已接纳账务数量。

报告记录每节点接收 Service 数量、Tick 与自身续批执行耗时、Hit/Snapshot Call 的 P95/P99 与最大值、从计划发起到完成的 P95/P99、实际完成率、发生器最大迟到、推送尝试/本地接纳/接收数量、直接拒绝的错误原因样本、进程堆占用、分配量和 GC 次数。原因样本来自已输出日志，日志队列丢弃时可能不完整；直接拒绝总数仍计入丢弃的日志。性能对比须保持接收 Service 数量、队列配置和是否启用剖析一致。另记录目标刷新总数、每组刷新次数的最小/最大值，以及结束时最久的到期延迟，避免通过少刷新得到看似更好的请求成绩。刷新工作耗时包含快照构造、编码和发送接纳，不包含邮箱排队；Call 延迟包含请求排队和返回，计划时间延迟另含发生器积压，以及 Hit 前的 Snapshot。窗口内迟到的请求会补发，窗口结束后不再补发，过载可能降低实际完成率；不能只看补发时的快速 Call 而忽略用户已经等待的时间。本地接纳也不保证远端接收。堆与分配量包含本进程内发生器及接收替身，短程样本不设生产 SLA，不代表完整游戏链路或真实在线容量验收；执行入口与结果位置见 README。

现有 [Online 混合调用测试](../nodes/online/onlineservice_load_test.go) 和[结算 Call 池/批次测试](../nodes/settlement/settlement_load_test.go) 提供可复现的短程样本。结算测试使用真实 Cluster Call、独立调用方 Service，每个来源只保留一个在途批次，按原 ID 重试，并逐档核对余额、版本、批次和操作数量；计时排除节点启动，延迟包含重试。参数分阶段比较并行数、连接数、邮箱和批次大小；确认模式对并行数各跑三轮，按吞吐中位数选择后续对比基线，不自动修改业务配置。

[读写混合测试](../nodes/settlement/settlement_mixed_load_test.go) 固定 64 个独立来源、每档 1,024 次 RPC。常态、入场高峰、核查高峰的写/读请求比例约为 90/10、70/30、50/50；这些是容量压测假设，不是线上采样；按业务请求结构连续提交，不等待真实牌局时长。写请求约九成为地鼠 64 项批次，其余为三人 Group；普通读查余额，核查场景另含少量已完成批次/操作查询，不模拟玩家逐锤查账。读跨来源钱包，校验返回的金额与版本属于某个完整提交快照。

混合测试每个配比运行三轮，先固定 10 个 MySQL 连接比较读写成员配比，再对候选比较 16 个连接；分别记录写入操作数/秒、查询数/秒、读写 P99、重试和连接等待，每档结束后核对全部钱包与唯一操作数，并分块清理本档账务样本（清理不计入吞吐）。不以总 RPC 数直接比较不同场景，避免批量写和廉价读的成本差异掩盖结果。运行命令与 JSON 位置统一见 README。

默认配置是演示起点，不表示生产最优值。结算压测在本机两个 Runtime、分散钱包、单条 Cluster 连接下进行；连接沿用 GSR 默认最多 32 个入站 Call 等待者，超出时连接暂停读取。样本不能外推为生产在线人数、热点吞吐、长期稳定性或客户端重连能力；运行方式与结果位置见 [README](../README.md)。

### 9.3 业务驱动的框架改进：结算服务池

结算需要同时服务多个牌桌和游戏来源，单个串行 Service 等待慢 SQL 会拖住后续请求。业务诉求是提高并行能力，同时沿用熟悉的 `Call → 返回结果或错误`，不让调用者为了并行重新学习一套 API 和异步协调方式。

以下是已完成的演进过程；当前实现以第 7 节和 PROTOCOL 为准。

| 阶段 | 做法 | 得到的能力与代价 |
| --- | --- | --- |
| 单个串行 Service | 调用方 Call，结算执行 SQL 后返回 | 调用直观，但同一 Service 内的请求逐个执行 |
| 业务层 Send 分发 | 入口把任务 Send 给多个执行者，完成后再 Send 回游戏 | 实现了并行，却要额外维护回执地址、结果命令、请求关联、错误封装和等待状态；结算服也要接收并传递调用方的回调路由 |
| GSR 服务池 | 在 v1.0.4 基线上用 `CreateServicePool` 在同一名称下组装多个串行 Service，调用方继续普通 Call | 多个调用方的请求可在不同成员上并行执行，结果关联与远端错误返回继续使用 GSR 原有机制；业务中的分发器和远程回调约定可以删除 |

问题不在 Send 本身，而在于为了执行并行，把原本一次请求与返回拆成了业务需要协调的异步流程。结算只需要理解资金请求、事务和回执，不需要知道结果应交给地鼠的哪个 Submission、斗地主的哪张桌，或对方如何注册回调。框架吸收成员选择和结果返回机制后，基础服务可以只依赖自己的结算契约。

这次改进保留了调用方已有的 API 和理解方式，将执行机制的复杂度集中到框架。它的前提是请求能独立执行：结算成员不共享内存钱包，权威余额由 MySQL 事务、行锁和唯一键保护。不能直接把拥有同一份可变状态的 Actor 池化，也不能把“多个来源可并行”理解成“单个同步 Call 不再等待”。

框架仍不决定业务幂等、退避、补偿或恢复策略；Call 超时后可能已入账，游戏仍保留原请求重试。真正的单向通知和独立异步业务流程继续使用 Send。可复用的评审规则见 [Go 代码规范：调用、超时与失败](GO-CODE-STYLE.md#34-调用超时与失败)。

### 9.4 按需复用的性能优化经验

地鼠和斗地主这轮优化主要减少了反复遍历与长回调造成的等待。新游戏先明确实际业务规模、处理频率和状态 owner，再用相同负载定位瓶颈；对象少、普通遍历足够时，保持直接写法。这些做法是可选择的节点内部实现，不是新增游戏的统一框架或必做步骤。

| 实测问题 | 本项目的做法 | 新游戏的适用条件与代价 |
| --- | --- | --- |
| 入场反复扫描大量满桌 | 按人数维护可加入集合，优先补人数较多的桌 | 高频选择已成为热点时使用。派生索引随入场、离开、封桌和回收一起更新，不能出现第二份独立维护的成员事实 |
| 每次周期唤醒都扫描尚未到期的桌 | 用到期顺序队列，只检查队首；刷新后移到队尾 | 当前所有桌周期固定，建桌和刷新产生的新截止时间不早于队尾，普通 FIFO 即可保持顺序。周期可变或截止时间会被独立修改时，需要重新评估排序方式 |
| 同一次回调集中刷新、构造快照和广播，其他请求长时间等待 | 限制每批工作量和软时间预算，通过自身 Send 续批 | 工作能在完成一个单元后暂停时使用；命中校验与内存扣返等必须一起提交的动作仍在同一回调完成。分批保持原 owner，不提供并行执行 |
| 批量广播使账务归批触发延后 | Tick 先归批账务，再推进刷新 | 两者没有必须先刷新的业务依赖时使用；按业务时效安排顺序，避免批量工作占满当前回调 |

实现入口见[地鼠选桌](../nodes/mole/moleservice.go)、[斗地主选桌](../nodes/landlord/roomservice.go)和[地鼠刷新调度](../nodes/mole/molespawn.go)。当前地鼠的批大小和软预算见[检查点与故障边界](#54-检查点与故障边界)，新游戏依据自己的单元成本和等待要求确定参数。软预算只在单元之间检查，不能中断一次慢操作，也不能代替独立等待边界。

跨回调分批需要同时说明以下边界：

- **状态与交错**：待处理工作及索引仍归原 Service；每批重新读取当前状态，桌的新增、删除和回收都要同步维护队列。自身消息在当前回调结束后才执行，其他请求可以在批次之间改变状态。
- **接纳与恢复**：最多保留一条续批在途，Send 接纳后才设置标记；未接纳时保留原工作，并有明确的后续唤醒来源。地鼠由后续 Pulse 补做，不在 Handler 内循环等待邮箱腾空；自身续批命令继续检查来源。
- **验证与收益**：保护分批期间的进入、离开、删除、唯一续批及满邮箱恢复，参考[分批用例](../nodes/mole/molespawn_test.go)。按[容量样本口径](#92-并行与容量取舍)同时核对请求尾延迟、发生器积压、刷新次数、刷新迟到及推送接纳/接收数量，避免少做工作或转移积压造成假改善。固定输入下等待减少，不直接等于吞吐能力同比提升。

优先保留在已确认业务规模内有收益、状态和失败边界容易解释的改动。普通调用方继续使用业务命令，无需知道内部索引、队列或续批标记；共享实现依据真实复用需要再提取。

## 10. 定海麻将：随机房与局末结算

[房间服务](../nodes/dhmj/roomservice.go)管理桌地址和入座预留，通过 [common/table](../common/table/directory.go) 维护可选桌、成员路由和预留期限，优先补人数最多的等待桌。创建等待桌时注册本桌服务名。[牌桌](../nodes/dhmj/attackservice.go)从等待阶段起持有四个座位、准备、登录路由和牌局状态。牌桌核对 Online 和入座预留，准备时读钱包，四人准备后封桌发牌。

[comDhmj](../nodes/access/comdhmj.go)先向目录解析地址，再直呼本桌入座。准备、快照、离桌和玩法动作都使用该地址。Join 结果未知时，Agent 回错并关闭连接，再按已知牌桌地址和当前登录尽力离桌。请求和回包见[定海麻将协议](PROTOCOL.md#16-定海麻将协议)。

麻将首次入座与恢复共用一个 Join，牌桌都要核对 Online 占用。恢复沿用同一座位，并按本游戏的结算回执窗口回收。

等待区和牌局共用一个事件序号。进桌人用本人快照建立基线。牌桌向在线同桌玩家发送座位、准备、发牌与后续操作事件。起手牌、摸到的暗牌、补花替换牌和个人操作选项只发给本人。推送未接纳时记录错误，快照仍提供最新状态和序号。快照中的四个座位公开牌面在终局后仍可读取。

牌桌通过 GSR After 驱动的 Pulse 推进服务端截止时间。弃牌窗口支持一炮多响，超时只将尚未答复的座位视为过。手动、托管和超时出牌共用同一状态变更入口。发牌先记录各自的 13 张起手牌，再按实际顺序记录补花、摸牌和出牌，每次推进最后发布生效的操作阶段。

副露修改后立即记录变更，再处理补牌及下一阶段。补杠通过裁决后更新原碰位置；抢杠胡保留原碰，直接公布终局。终局事件一次公布全部赢家和台数，快照提供相同结果。

在线玩家可手动切换托管，普通摸牌后连续两次出牌超时自动开启。局中离开时，本桌清除推送地址及当前登录的操作权，并开启托管。重登在同一次 Join 内更新原座的当前登录和推送地址，解除局中托管，再返回本人快照。旧登录的操作和离桌请求会被拒绝。

主动取消托管和重登按同一规则交回操作权。人工截止时间未到时保留当前轮次和原截止时间，已到期则先按现有规则推进。恢复人工操作时重置超时计数，变化沿用牌桌事件广播。

[分值表](../nodes/dhmj/scoring.go)按倍率档、点炮或自摸和台数取倍率，再乘底分。随机房默认倍率档 5、底分 100、每人手续费 50，准入余额 3000。流局由庄家分别向三家支付一个底分，四人均计手续费。

[牌桌的 `tableTickCommand`](../nodes/dhmj/attackservice.go)推进截止时间并发出玩法事件，再检查是否需要结算。玩家操作触发终局时，后续 Tick 尝试结算。超时动作在 Tick 里裁出终局时，同一次 Tick 先发终局事件，再尝试结算。房间服务在排空或清理时也可唤醒本桌 Tick。

[结算流程](../nodes/dhmj/roundsettlement.go)固定生成一次 OperationID、四人手续费及理论付款，先写入 Redis，再调用 `settlementwrite.SettleTransferGroupWithFeesCommand`。Redis 单次操作最多等 250ms，结算 Call 的等待范围见[调用与超时](#72-调用与超时)。有效回执提供实扣费用、牌局扣返、余额与版本，[本人快照](PROTOCOL.md#快照与终局数据)可读到该结果。有回执后尝试删除 Redis 待记录，删除失败只重试清理。

Call 超时、临时故障或回执不完整时，牌桌间隔至少 1 秒重提同一份请求。确定性契约或账务错误暂停自动重试并保留记录。故障边界见[持久化汇总](#8-持久化与故障边界汇总)。

等待中或结算确认后，在线玩家离桌即释放座位。原桌在结算确认前保留离线玩家的座位。牌桌确认有效回执后尝试向在线玩家推送本人结果，离线座位的 30 秒回看窗口从此次确认开始。窗口内重登可从原桌快照取得本人回执，Redis 待记录删除失败时仍可读取回执。

携游戏占用的座位在回看窗口内保留原占用。玩家看完主动离桌，或离线座位到期回收时，先撤销目录路由，再条件释放原占用；释放结果未知时保留回收身份并重试。仅恢复请求确认原座不存在时不会另选新桌。

牌桌 Pulse 回收到期离线座位，并向目录核对实际成员。目录确认已入座的预留，释放未入座的过期预留，或在新登录未入座时恢复原成员路由。最后一个座位释放后，牌桌确认无有效预留且 Redis 待记录清理完成才退出，Pulse 随后停止。

### 节点换代与停服

[MainService](../nodes/dhmj/main_service.go) 启动时取得本地进程锁，向 Online 登记实例并加载 Redis 待结算请求，然后开放 Cluster。新进程从空桌启动，用 GSR After 逐笔补交原结算，确认后删除待记录。相同 NodeID 重启使用原结算日志。换代、租约过期后的入桌沿用[公共桌协议](PROTOCOL.md#13-公共桌协议)。

续约间隔与本地时间余量沿用[地鼠的进程租约](#51-规则与状态归属)。MainService 将续约后的截止时间发给目录，牌桌随现有成员核对读取该时间。牌桌本地截止后暂停手动与托管操作，只允许 Pulse 向同进程目录确认续约。节点实际到期时，目录拒绝业务、牌桌停止新的结算提交，MainService 结束运行。已发出的结算以原 OperationID 核对并幂等补交。

麻将沿用[同房滚服规则](#41-同房间滚服)。待结算记录按 `redis_key:NodeID` 隔离。被分配的实例接收新入座预留。第四人准备时，目录再次核对当前接客节点再封桌。

同房切换后，旧节点拒绝新入座和开局，回收等待桌，已开局的桌继续操作、托管、重登及结算。结算确认后，旧桌先向在线玩家发出回执，再释放其座位。结算时离线的玩家沿用上文的 30 秒窗口，期间可重登回看。旧节点确认所有桌已清理退出、待结算 Hash 已清空，再向 Online 确认排空并退出。牌桌异常退出且未确认清理时，目录不会报告排空完成。运维调用见[游戏节点房间运维](PROTOCOL.md#游戏节点房间运维)。

## 11. 后续工作

以下内容尚未实现，或仍需业务方案/部署验收；不属于前文的当前能力。

| 方向 | 待完成内容与边界 |
| --- | --- |
| 牌局资金预留（草案，暂不实现） | 为牌局预留额度，附属小游戏实时使用剩余可用余额；不再按“游戏期间禁止整个钱包的其他扣款”推进。额度、封顶基准、并发与异常释放规则待确认，见下方草案。 |
| 第三方认证 | 微信、苹果及渠道尚未接入；接入时再定义身份映射与认证校验，成功后复用平台 Token 登录。不预建空 Provider 或新节点。 |
| 历史存储 | 短 ID、按日表、冷热归档和清理策略尚未实施；不能在破坏原 ID 幂等约束的情况下直接删除去重记录。 |
| 容量与部署 | 当前性能验证以 12,000 在线为边界，100,000 仅保留容量余量，不作为当前压测验收或增加设计复杂度的依据。持续负载、真实慢客户端积压、全量重连、热点钱包、认证峰值及生产 WSS 仍需专门验收；当前 Gate 模板上限不是这些容量承诺。 |
| 客户端与自动恢复 | 当前是 CLI，没有图形 UI 或自动重连；自动故障切换、监督拉起、Online 自动重建和进行中牌局恢复均未实现，是否增加需另行确认。 |

### 11.1 牌局预留与附属小游戏草案

本节仅记录候选方案，暂不实现，不代表已有接口或业务能力。需求是在斗地主、麻将等主游戏界面中，允许玩家在间隙操作实时扣款的附属小游戏。

- 使用同一个权威钱包，候选关系为“小游戏可用余额 = 钱包总余额 − 牌局预留额度”。预留不提前扣款；普通扣款只使用未预留部分，纯入账可以增加可用余额。结算服只理解通用资金预留与扣返，不理解游戏内部状态。
- 本局可按预留额度封顶，赢家按实扣分配。此项会改变当前按钱包余额封顶的基准；初始额度、倍率提高时是否追加、是否允许主动补充，以及不足时如何处理，均需另行确认。
- 预留、扣返和释放应由权威账务事务协调，避免主游戏与小游戏花掉同一份余额；占用身份、幂等终态、Call 超时、断线重登、节点重启及记录丢失后的处理仍需设计。
- 客户端需要统一的钱包版本更新规则，防止两种游戏的回执交错覆盖。access 可能调整为“一个主游戏 + 允许并行的附属小游戏”；当前仍使用现有游戏进入互斥。

当前实现保持第 6、7 节所述行为：没有牌局资金预留，斗地主按钱包余额封顶结算。后续有明确业务需求时，再确认这份草案及实施范围。
