# 同房滚服设计与调用链

本文以三人斗地主房间 `1001` 为例，把接客节点从 `landlord-01` 切到 `landlord-02`，依次说明启动、预检、切换、玩家分流和旧节点排空。 [控制台操作](../nodes/online/README.md#滚服控制台) · [完整 RPC 契约](PROTOCOL.md#24-节点租约与房间滚服)

## 1. 业务目的

升级房间进程期间，玩家继续使用房号 `1001`。新玩家去新节点匹配，旧节点上已经开局的玩家继续叫抢、出牌、托管和结算，断线重登仍可恢复原座。旧节点回收等待桌和打完的桌，确认占用和待结算记录都处理完后自行退出。

**切换成功**表示 Online 已改变新占用的分配目标。**排空完成**表示旧实例确认原有业务已收尾。房间 `1002` 有自己的候选节点、接客分配和修订号，切换 `1001` 只更新该房。

## 2. 概要设计

| 标识 | 在本例中的含义 |
| --- | --- |
| `RoomID` | 玩家选择的房号 `1001`。一个游戏可开多间房，房号全局唯一 |
| `NodeID` | GSR 寻址使用的 `landlord-01` 或 `landlord-02`。两者同属 `1001`，各有独立地址，同一 NodeID 只归属一间房 |
| 实例 ID | 一次进程启动的身份。同一 NodeID 重启会取得新实例 ID。节点登记、预检和排空确认都核对实例 |
| `revision` | 房间分配的版本。本例假设旧节点已接客且修订号为 1，切换后为 2 |
| `ClaimID` | 账号本次游戏占用的身份。占用记录带房号、NodeID 和实例 ID，换连接时仍可沿符合条件的原占用恢复 |

Online 分别保存房间分配和账号占用。Redis 脚本先检查原占用及其租约。原占用仍有效就返回原路由，否则按该房当前接客分配创建新占用。

```mermaid
flowchart LR
    Switch["切换房间 1001 · revision 1 → 2"] --> Route["新占用分配给 landlord-02"]
    NewPlayer["无有效占用的账号"] --> Route
    Route --> NewTable["landlord-02 选桌"]
    OldPlayer["旧局玩家重登"] --> Claim["查原占用 · landlord-01 与原实例"]
    Claim --> OldTable["landlord-01 恢复原座"]
    OldTable --> Drain["完成旧局 · 结算 · 排空"]
```

计划滚服时，两台进程同时运行，使用不同 NodeID 和独立的地址、进程锁与结算日志。配置里的 `room_admin.rooms[].nodes` 是候选集合，接客节点由 Online 的房间分配决定。 [房间配置](../configs/online-01.yaml) · [节点地址表](../configs/nodes.yaml)

## 3. 代码设计与状态归属

| 代码 | 持有或更新的状态 |
| --- | --- |
| Online [房间分配](../nodes/online/gamerooms.go)、[实例租约](../nodes/online/gamenodes.go)及[账号占用](../nodes/online/gameclaims.go) | Redis 房间 Hash 保存接客节点、修订号和最近一次切换。每个账号一条占用。每个 NodeID 保存房号归属、当前实例和有 TTL 的租约 |
| Online [房间运维 Service](../nodes/online/room_admin.go) | 经 HTTPIngress 接收操作，调用 Online 及候选节点的 `room`，返回预检结果、切换结果和排空进度 |
| 斗地主 [MainService](../nodes/landlord/main_service.go) | 保存租约截止时间和房间 ServiceID，以 GSR `After` 续约和刷新房间分配，检查节点退出条件 |
| 斗地主 [roomService](../nodes/landlord/roomservice.go) | `gamenode.Room` 保存本实例的 `Mode` 和 `DrainRevision`。选桌目录维护成员及预留，`table.LiveTables` 跟踪每张旧桌的清理阶段和服务退出 |
| 斗地主 [AttackService](../nodes/landlord/attackservice.go) | 每桌持有牌局、座位、当前登录身份、`draining` 和结算进度。状态由本桌 mailbox 串行更新 |
| [Access 牌桌接线](../nodes/access/component_table.go) | 用 Online 回包中的实际 NodeID 访问房间服务。组件持有实际房号、桌 ID 和牌桌 ServiceName，用于操作和推送校验 |
| [结算写池](../nodes/settlement/settlementwriteservice.go)与[斗地主 Journal](../nodes/landlord/landlordjournal.go) | MySQL 保存资金终态，斗地主按 `redis_key:NodeID` 保存本节点的原结算请求，确认后清理 |

MainService 给同一个斗地主房间服务注册 `landlord` 和 `room` 两个名字。Access 调 `landlord` 找桌，控制台调 `room` 预检和查看进度。找到桌以后，Access 用返回的 ServiceName 直呼牌桌。

默认配置里，房间记录是 `gsrdemo:online:game:room-id:1001`，旧节点实例租约是 `gsrdemo:online:game:lease:landlord-01`，旧节点待结算日志是 `gsrdemo:landlord:pending:landlord-01`。新旧节点的结算日志各自独立，游戏占用按 UserID 单独存放。 [Online 配置](../configs/online-01.yaml) · [旧节点配置](../configs/landlord-01.yaml)

## 4. 从启动到旧节点退出

### 4.1 启动新实例并登记租约

保持 `landlord-01` 运行，另起终端启动 `landlord-02`。

```sh
./bin/landlord -config configs/landlord-02.yaml
```

启动取得本地进程锁并生成实例 ID。MainService 通过 `gamenode.Process.Register` 调用 `StartGameNodeCommand`，向 Online 登记 NodeID、房号和实例。随后读取本节点账务日志，创建房间服务和已有待结算的恢复任务，再开放 Cluster。

房间服务启动时通过 `gamenode.Room.Refresh` 读取分配。当前接客的仍是 `landlord-01`，所以新节点保持 `standby`。Online 租约 TTL 是 30 秒，斗地主通常每 10 秒续约，本地截止时间预留 5 秒余量。续约后 MainService 用 `updateNodeLeaseCommand` 更新房间服务的截止时间，牌桌再通过本地核对同步。 [进程与续约](../common/gamenode/process.go)

### 4.2 预检并确认切换

在控制台选「斗地主 1001」，目标选 `landlord-02`。预检先 Call Online 的 `GetRoomNodeCommand` 取得当前节点和修订号，再向目标节点的 `room` 调用 `CheckRoomTargetCommand` 和 `GetRoomStatusCommand`。这一步核对目标房号、游戏、节点、实例和接客就绪状态。

点确认时，运维 Service 再核对目标实例，并调用 `SwitchReadyRoomNodeCommand`。Redis 在同一脚本里检查房间归属、预期修订号、目标房号、目标租约和上一轮排空。通过后原子写入新接客节点、实例、修订号和切换记录。 [预检与确认](../nodes/online/room_admin.go) · [原子切换](../nodes/online/gamerooms.go)

| 房间状态 | 切换前 | 切换提交后 |
| --- | --- | --- |
| 接客分配 | `game_node=landlord-01, revision=1` | `game_node=landlord-02, revision=2` |
| 最近切换 | 首次开房记录 | 写入新实例、`previous_node=landlord-01`、原实例 ID、操作者及切换时间。Redis Hash 中 `drained_at_ms=0` |
| 旧账号占用 | 指向 `landlord-01` 和原实例 | 沿用原值，继续由原实例处理 |

### 4.3 新玩家入新桌，原玩家回原座

- **新玩家**发 `EnterTable(game="landlord", room_id="1001")`。Access Call `ClaimRoomGameCommand`，取得 `landlord-02` 的占用。在该节点依次 Call `landlord.ResolveCommand` 和本桌的 `TableJoinGameCommand`。如果新节点还处于 `standby`，Resolve 会先刷新分配，确认接客后再选桌。
- **原玩家**重登收到 `resume_game` 后，用 `resume_only=true` 请求恢复。Access 用 `GetGameCommand` 读到 `landlord-01` 的原占用，再 Call `landlord.ResumeCommand` 和原桌的 `TableJoinGameCommand`。本桌核对 LoginID、Membership 和原占用，更新座位推送地址，解除局中托管。
- **旧等待桌的玩家**随排空释放原占用。收到离座推送或恢复返回 `original_table_gone` 后，可另发普通 EnterTable，在同房重新匹配。

同一游戏的普通入桌也优先使用有效原占用。比如旧局玩家请求 `1002`，若仍恢复到 `1001` 的原桌，客户端按回包中的 `snapshot.room_id` 显示实际房号。 [入桌各分支](PROTOCOL.md#13-公共桌协议) · [Access 入口](../nodes/access/agent_table.go)

### 4.4 旧节点进入排空

MainService 定期用本地 `refreshRoomRouteCommand` 让房间服务查询 Online 的分配。观察到切换后，新节点从 `standby` 进入 `serving`，旧节点从 `serving` 进入 `draining`，记录 `DrainRevision=2`。即使旧进程曾错过自己接客的状态，只要切换记录中的原 NodeID 和实例 ID 都匹配，它也会进入排空。

排空中的房间服务拒绝新的 Resolve。等待桌的最后一次 Ready 会通过本地 `checkRoundStartCommand` 刷新分配，按核对时的接客状态决定能否开局。已开局的牌桌继续处理本桌的动作和托管。

房间服务通过 `LiveTables.Sweep` Send `tableTickCommand` 唤醒要清理的桌。牌桌用 `reconcileReservationsCommand` 上报实际成员和阶段，取回目录的 `draining` 状态。房间服务在发送唤醒后即可继续工作。 [房间状态刷新](../common/gamenode/room.go) · [斗地主开局与排空入口](../nodes/landlord/landlordroom.go)

| `LiveTables` 阶段 | 排空时如何处理 |
| --- | --- |
| `Waiting` | 未开局。回收座位和原占用，通知在线玩家离座 |
| `Playing` | 已开局，包含叫、抢和出牌。保持原座、托管和重登流程 |
| `Settling` | 已结束，结算待确认。保留参与者及其占用，以同一 OperationID 和金额重试 |
| `Cleaning` | 牌局已经结算，继续回收座位和占用，并清理待记录 |
| `Cleared` | 本桌清理完毕，目录核对无有效预留后本桌退出。控制台在目录确认退出前仍计入清理中 |

### 4.5 结算、释放占用和停止旧节点

1. **确认账务。** 牌桌保存原请求，再 Call 写池的 `SettleEqualGroupCommand`。结果未知由 Pulse 按原请求重试。有效回执将操作标记为 `committed`，设置 `cleanupPending`，然后发起个人回执推送并尝试删除 Redis 待记录。删除成功才清除 `cleanupPending`，删除失败只重试清理。
2. **释放座位和占用。** 牌桌先本地 Call `releaseCommand` 撤销原座路由，再 Call Online 的 `ReleaseGameCommand(userID, "landlord", "landlord-01", claimID)`。Online 核对游戏、节点和原 ClaimID 后条件删除。释放结果明确后，牌桌发送离座事件并清除座位。结果未知时保留回收身份供后续重试。
3. **确认牌桌退出。** 无人、无有效预留且待记录清理完后，本桌退出。目录通过 `LiveTables.Sweep` 观察到 Service 已结束，才移除跟踪。桌在上报清理完成前异常退出时，目录记录 `unverified`，排空仍待确认。
4. **确认排空并停机。** `LiveTables.Drained()` 成立后，`refreshRoomRouteCommand` 返回旧节点的排空修订号 2。MainService 再检查本节点结算日志的 Redis `HLEN` 为 0，并持有效租约调用 `ConfirmRoomDrainCommand("landlord", "1001", "landlord-01", oldInstanceID, 2)`。Online 保存 `drained_at_ms`。旧节点随后退出，控制台仍可读取完成时间。

[盘局结算与回收](../nodes/landlord/attackservice.go) · [桌退出跟踪](../common/table/live.go) · [节点排空确认](../nodes/landlord/main_service.go)

## 5. 主要 API 速查

### 运维 HTTP

Online 的 MainService 先注册本地 `room-admin`，再调用 `self.Node().OpenHTTP`。路由通过 `http.ServeMux` 分发。Handler 用 `HTTPIngress.CallName` 将状态查询、预检和切换交给 `room-admin`，等待上限为 3 秒。运维 Service 在节点内查询或更新接客分配，通过 Cluster 查询游戏节点的状态。 [监听配置](../nodes/online/README.md#房间配置) · [启动源码](../nodes/online/main_service.go) · [HTTP 接入教程](gsr-game-business.html#/28)

| 请求 | 处理入口 | 关键参数和结果 |
| --- | --- | --- |
| `GET /` | HTTP Handler | 返回嵌入的控制台页面 |
| `GET /api/rooms` | HTTP Handler | 返回已配置的房间和候选节点 |
| `GET /api/rooms/landlord/1001` | `roomAdminStatusCommand` | 当前分配、最近切换记录与节点进度 |
| `POST /api/rooms/landlord/1001/precheck` | `roomAdminPrecheckCommand` | JSON 传 `target`，返回 `current_node`、`target`、`instance_id` 及字符串形式的 `revision` |
| `POST /api/rooms/landlord/1001/switch` | `roomAdminSwitchCommand` | JSON 传预检返回的 `target`、`instance_id`、`revision`，以及 `operator`。成功返回新修订号 |

确认时原样使用预检返回的实例和修订号。例如本轮预检返回修订号 1，确认 JSON 使用 `"revision": "1"`。 [HTTP 实现](../nodes/online/room_admin_http.go)

### GSR 调用

| 阶段 | 主要命令 | 关注的结果 |
| --- | --- | --- |
| 登记和续约 | `online.StartGameNodeCommand`、`online.RenewGameNodeCommand` | 剩余租约毫秒，0 表示未取得或无法续约 |
| 预检和状态 | 目标节点 `room` 的 `CheckRoomTargetCommand`、`GetRoomStatusCommand` | 目标实例 ID、房号、角色和各阶段桌数 |
| 房间分配 | `online.GetRoomNodeCommand`、`online.SwitchReadyRoomNodeCommand`、`online.GetRoomRolloutCommand` | 当前分配、切换后的修订号和最近切换记录 |
| 进入和恢复 | `online.ClaimRoomGameCommand`、`online.GetGameCommand`、`landlord.ResolveCommand`、`landlord.ResumeCommand`、本桌 `TableJoinGameCommand` | 原占用或新占用、牌桌 ServiceName 和本人快照 |
| 旧桌收尾 | 本地 `refreshRoomRouteCommand`、`tableTickCommand`、`reconcileReservationsCommand`、`releaseCommand`，跨节点 `SettleEqualGroupCommand`、`ReleaseGameCommand` | 排空候选修订号、桌阶段、实际扣返和占用释放结果 |
| 排空确认 | `online.ConfirmRoomDrainCommand` | 本次切换的排空确认时间 |

顺序参数和完整回包见[滚服 RPC](PROTOCOL.md#24-节点租约与房间滚服)、[斗地主 RPC](PROTOCOL.md#26-landlord凑桌与牌桌操作)和[牌类节点内协作](PROTOCOL.md#33-牌类房间服务与牌桌)。

## 6. 失败边界与验收

| 情况 | 当前行为 |
| --- | --- |
| 预检后目标重启，或房间已经被另一操作切换 | 实例 ID 或修订号变更，确认失败。刷新当前分配并重新预检 |
| 切换回包丢失 | 留在当前房间刷新状态。目标节点、实例 ID、操作者和下一修订号都吻合时，控制台确认已切换 |
| 旧局仍在结算，或待结算日志删除失败 | 旧节点继续续约和收尾。控制台等原实例确认排空 |
| 旧节点崩溃或失去租约 | Online 在查询或申请占用时回收已失效的原占用。原牌局内存随进程结束。同一 NodeID 用原配置重启，可补交本节点已写入 Redis 的结算请求 |
| 上一轮尚未确认排空 | 原租约有效时拒绝下一次切换。原租约失效后可重新预检，旧节点的结算和清理结果仍需核对 |
| 排空确认回执丢失 | 按原实例和修订号重试，已保存的确认返回同一时间。若记录已被后续切换覆盖，已清理完成的旧节点可以退出，后续记录由相应实例确认 |

验收同时看新旧两侧。新账号进入 `landlord-02`，原账号重登回到 `landlord-01`。打完旧局后核对个人结算、占用释放、`drained_at_ms` 和旧进程退出。现有斗地主滚服用例也覆盖等待桌回收、结算服务中断、跨房恢复及释放后换房。 [斗地主滚服用例](../nodes/access/access_landlord_rolling_test.go) · [运行验收](../README.md#同房滚服验收)
