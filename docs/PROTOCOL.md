# 业务协议与节点调用

客户端接入先看 C/S，节点之间按调用目标查 RPC。节点内只列业务 Service 之间的协作，最后串起主要调用链。状态归属、调度和恢复策略见 [DESIGN.md](DESIGN.md)，运行与生成命令见 [README.md](../README.md)。

## 1. 客户端 C/S 协议

### 1.1 传输与通用约定

客户端只连接 access。消息编号和字段定义见 [game.proto](../nodes/access/proto/demo/v1/game.proto)，客户端请求由 [Agent](../nodes/access/agent_handlers.go) 和各游戏组件注册。

| 项目 | 当前约定 |
| --- | --- |
| 传输 | GSR v1.0.4 MAC WebSocket；握手、序号和 MAC 由 Gate 处理，业务使用 Protobuf Envelope；MAC 不加密载荷 |
| Envelope | `msg_id uint32`、`request_id uint32`、`payload bytes` |
| 请求与响应 | `KIND_REQUEST` 使用非零 `request_id`，`KIND_RESPONSE` 携带原 `request_id` |
| 服务端推送 | `KIND_PUSH` 使用 `request_id=0`，按所属游戏的事件规则更新状态 |
| 身份与路由 | 客户端不填写 UserID、LoginID、节点或 Service 地址，由 Agent 根据当前连接补齐 |
| 进入准入 | 游戏请求要求已登录。同一账号同一时间只占用一款游戏。入桌核对 Online 绑定和占用，桌内请求核对座位上的 LoginID 和成员状态 |
| 64 位整数 | 银子、UserID、SpawnSeq、Turn、版本和修订号在 TS 中使用 bigint，不先转 Number 再计算 |
| 消息交错 | 推送与其他请求响应可能交错；按当前路由、事件序号和余额修订号处理，不用到达顺序推断业务先后 |

只需确认操作成功的请求共用空响应 `1005 ActionAck`。牌面由事件或快照更新。出牌、命中超时时，先按业务协议核对状态，保留原操作身份。

#### 错误与连接关闭

通用错误为 `9001 ErrorResponse{code, message}`，关联原 `request_id`。客户端类别为 `1 INVALID_REQUEST`、`2 UNSUPPORTED_MESSAGE` 和 `3 INTERNAL`。具体 Domain Code 留在节点内部。

认证或登录失败，以及入桌结果未知或后端回包无效时，Access 封闭后续客户端业务，尝试写出错误后关闭连接。其他业务拒绝通常保留连接。发送、替换和断线清理见[接入设计](DESIGN.md#33-失败替换与断线)。

### 1.2 认证与登录

| 接口 | 请求 ID → 响应 ID | 请求字段 | 成功响应与边界 |
| --- | --- | --- | --- |
| PasswordAuth | 1003 → 1004 | `username string`、`password string` | `user_id uint64`、`access_token string`、`expires_at_ms int64`；只完成认证，不建立登录 |
| Login | 1001 → 1002 | `access_token string` | `user_id uint64`，可附 `resume_game string` 原游戏提示。验证 Token、绑定 Online 后成功，同连接只成功登录一次。提示为空不代表获准进入其他游戏 |

用户名为 1～64 字节，仅允许 `A-Z`、`a-z`、`0-9`、`_-.`，密码为 1～128 字节。Token 是 43 字符的 Base64URL 字符串；有有效 Token 时可直接 Login，无需再次提交密码。

普通断线后 Token 仍可用于后续登录。已登录的连接可继续使用到会话结束。认证和凭据生命周期见[登录设计](DESIGN.md#32-密码认证与-token-登录)。

### 1.3 公共桌协议

[Access Agent](../nodes/access/agent_table.go) 统一接收桌生命周期请求。`game` 可选 `mole`、`landlord` 和 `dhmj`。入桌按 `game` 找组件，后续请求按连接已进入的桌路由分发。

| 操作 | 请求 ID → 响应 ID | 请求字段 | 成功响应 |
| --- | --- | --- | --- |
| `EnterTable` | 1301 → 1302 | `game string, resume_only bool, room_id string` | `EnterTableResponse.result`，三种结果见下表 |
| `ReadyTable` | 1311 → 1005 | 空 | `ActionAck`，斗地主或麻将确认准备，准备和开局状态由事件通知。地鼠入桌即玩 |
| `GetTableSnapshot` | 1321 → 1322 | 空 | `GetTableSnapshotResponse.snapshot`，恢复当前可见场景 |
| `LeaveTable` | 1331 → 1005 | 空 | `ActionAck`，清除本连接的当前桌路由 |

#### 入桌请求与结果

| 入桌方式 | 请求参数与查找范围 |
| --- | --- |
| 普通入桌 | 传 `game`，`resume_only=false`，用 `room_id` 选房，省略时使用默认房。Online 优先返回有效的原占用。同一游戏沿用原房间和节点，另一游戏返回下表中的 `resume_game`。无有效占用时才申请新占用。 |
| 恢复原座 | 登录或入桌回包带 `resume_game` 时，以该值为 `game`，传 `resume_only=true`，省略 `room_id`。只恢复已有占用的原座。原占用已经失效或释放时，返回 `original_table_gone`。 |

| 入桌结果 | 客户端处理 |
| --- | --- |
| `snapshot TableSnapshot` | 已入桌，应用快照。用 `snapshot.room_id` 显示实际房号，包括跨房请求恢复到了原房的情况 |
| `resume_game string` | 账号仍占用该游戏，对该游戏发起 `resume_only=true` 的请求 |
| `original_table_gone` | 原座已消失且原占用已释放，或已经查不到有效原占用。Access 清除本连接的旧桌路由，客户端可以在当前连接另发普通 `EnterTable` 重新选房 |

恢复时游戏节点报告占用变更，Access 向 Online 核对当前占用。超时和通信故障走[错误处理](#错误与连接关闭)。

#### 离桌与占用释放

地鼠离桌成功表示成员已移除。该账号有待入账的命中时，离桌可以先回 `ActionAck`，占用在结清后释放。没有待入账命中时，确认原占用已释放后才回执。斗地主和麻将的局中离桌撤销当前连接的操作权，座位保留并由服务器托管。Leave 未确认时可按原路由重试。 [地鼠离桌契约](#25-mole进入与桌内操作)

#### 恢复场景

`TableSnapshot` 带 `table_id, room_id, seat, phase, players, revision`。`seat` 是本人座位，players 带 `user_id, seat, ready`。玩法场景通过 `oneof state` 返回，分别为 `mole`、`landlord`、`dhmj`。

斗地主和麻将用入桌或主动快照的 `revision` 建立基线，只按序应用同桌的新事件。缺号或等待更新超时时请求快照。重登先走 EnterTable 恢复原座，再以本人快照为基线。地鼠的目标快照和余额修订号分开处理。

### 1.4 地鼠协议

通过公共桌协议入场后，可对当前目标提交 Hit。 [Access 地鼠接线](../nodes/access/commole.go)

| 接口 | 请求 ID → 响应 ID | 请求字段 | 业务响应 |
| --- | --- | --- | --- |
| Hit | 1021 → 1022 | `action_id string`、`spawn_seq uint64`、`hole int64`（0～8） | 三种结果见下表 |

| HitResponse | 字段与客户端处理 |
| --- | --- |
| `hit.status=accepted` | 含 hit 与 silver。更新即时余额并继续玩法，后台完成入账 |
| `hit.status=rejected` | 原操作的明确拒绝结果。只带 hit，按未扣返处理 |
| `rejection="target_unavailable"` | 本次目标失效且未记账，只带 rejection。刷新快照后可用新 ActionID 操作新目标 |

其余失败走[通用错误](#错误与连接关闭)。结果未知时保留原 ActionID，后续按当前场景和余额基线恢复。

#### 目标快照与余额校正

| 推送 | MsgID | 主要字段与含义 |
| --- | ---: | --- |
| `SnapshotPush` | 1061 | `snapshot TableSnapshot`，当前桌和本人玩法状态 |
| `BalancePush` | 1062 | `silver Balance`，用绝对余额校正显示值 |

| 数据 | 字段 | 客户端使用约定 |
| --- | --- | --- |
| MoleSnapshot | `server_ms int64`、`targets[]`、`hits[]`、可选的 `silver Balance` | hits 只含本人记录，silver 仅在入桌响应出现。公共快照固定为 playing，事件 revision 为 0，座位从 0 开始 |
| Target | `spawn_seq uint64`、`hole int64`、`deadline_ms int64`、`claimed bool` | 操作当前目标实例，不能只按洞位命中 |
| Hit | `hit_id/action_id/status string`、`debit/credit int64`、`spawn_seq uint64`、`hole int64` | 同一已接纳操作不重复加减；ActionID 在当前登录内不复用 |
| Balance | `balance int64`、`available int64`、`revision uint64`；可选 `confirmed ConfirmedSilver` | balance 和 available 非负，revision 从 1 开始；balance 是显示余额，available 不含待确认奖励，按新 revision 采纳绝对值 |
| ConfirmedSilver | `amount int64`、`version uint64` | 确认金额和数据库版本一起出现；省略不等于零，不能覆盖已知确认值 |

`EnterTable` 通过 `snapshot.mole.silver` 建立余额基线。即时 Hit 的 silver 可省略 confirmed。余额推送是绝对值，仅在回执改变显示余额时发送。重进以新基线重建。 [余额与恢复规则](DESIGN.md#5-地鼠即时玩法与后台入账)

### 1.5 斗地主协议

入桌、准备、离桌和快照使用[公共桌协议](#13-公共桌协议)。下表列出专属请求。 [Access 斗地主接线](../nodes/access/comlandlord.go)

| 接口 | 请求 ID → 响应 ID | 请求字段 | 当前成功响应 |
| --- | --- | --- | --- |
| `LandlordCallRequest` | 1171 → 1005 | `turn uint64, yes bool` | 已处理叫或不叫 |
| `LandlordRobRequest` | 1181 → 1005 | `turn uint64, yes bool` | 已处理抢或不抢 |
| `LandlordPlayRequest` | 1121 → 1005 | `turn uint64, cards int64[]` | 已出牌或不出，空 cards 表示不出 |
| `LandlordTrusteeRequest` | 1201 → 1005 | `enabled bool` | 本人托管已达到请求状态 |

#### 牌桌推送

推送均带 `table_id` 和本桌递增的 `revision`。同桌在线玩家收到事件，发牌和结算按接收者生成内容。首次入桌用本人快照建立基线。

| 推送 | 消息 ID | 主要字段与含义 |
| --- | --- | --- |
| `LandlordSeatPush` | 1191 | `user_id, seat, joined, ready`。坐下、准备取消或回收座位 |
| `LandlordReadyPush` | 1192 | `user_id, seat, ready`。玩家准备 |
| `LandlordDealPush` | 1193 | `hand, turn, turn_seat, start_ms, deadline_ms, server_ms, redeals`。每人只收到自己的手牌，等待服务器开放叫地主 |
| `LandlordBidPush` | 1194 | `user_id, rob, yes, phase, turn, turn_seat, start_ms, can_act, deadline_ms, server_ms, candidate_seat, landlord_seat, multiplier, bottom, redealt`。叫抢及确定地主 |
| `LandlordPlayPush` | 1195 | `user_id, cards, remaining, phase, turn, turn_seat, start_ms, can_act, deadline_ms, server_ms, last_cards, last_seat, winner_seat, multiplier`。空 cards 为不出 |
| `LandlordTurnPush` | 1198 | `phase, turn, turn_seat, deadline_ms, server_ms`。动画等待结束，服务器开放当前轮次 |
| `LandlordTrusteePush` | 1197 | `user_id, trustee, start_ms, deadline_ms, server_ms`。托管状态和当前时间信息 |
| `LandlordSettlementPush` | 1196 | `settlement`。每人只收到自己的实际扣返和确认余额 |

#### 轮次、快照与金额

| 快照字段组 | 字段与类型 | 含义 |
| --- | --- | --- |
| 阶段 | `TableSnapshot.phase string` | waiting/calling/robbing/playing/finished |
| 座位 | `turn_seat/last_seat/landlord_seat/candidate_seat/winner_seat int64` | 座位从 0 开始；未确定的地主/候选/胜方为 -1，last_seat 无值时也为 -1 |
| 轮次与时间 | `turn uint64`、`deadline_ms/start_ms/server_ms int64`、`can_act bool`、`redeals int64` | turn 用于操作校验；动画等待时 can_act=false、start_ms 为预计开放时间；开放后 deadline_ms 为人工截止或托管自动执行时间；无对应时间点时为 0 |
| 玩家状态 | `TableSnapshot.players[].landlord` 含 `remaining/call_choice/rob_choice int64`、`trustee bool` | 按对应座位返回。choice 为 0 未决定、-1 否、1 是 |
| 牌面 | `hand/bottom/last_cards int64[]` | hand 仅本人手牌；bottom 确定地主后公开；last_cards 为上一手牌 |
| 倍率 | `multiplier int64` | 全桌统一倍率 |
| 结算 | 可选 `settlement LandlordSettlement` | 无本局结算操作时不携带 |
| LandlordSettlement | `operation_id/status/reason string`、`debit/credit/balance int64`、`version uint64` | status 为 pending/committed；pending 的 debit/credit 为 0，committed 的 debit/credit 为实际扣返，balance/version 为确认值 |

牌编码为四种花色的 `0x01..0x0d`、`0x11..0x1d`、`0x21..0x2d`、`0x31..0x3d`，加小王 `0x4e`、大王 `0x4f`；比较顺序为 3..K、A、2、小王、大王。每张牌使用实际不重复编码。具体牌型、叫抢和超时规则见[斗地主设计](DESIGN.md#6-斗地主牌桌与局末结算)与 [cards.go](../nodes/landlord/cards.go)。

出牌事件展示动作，Settlement 展示确认后的个人扣返。若快照中的结算仍是 pending，继续显示上次确认余额，等待个人回执或后续快照。

等待动画时，客户端以服务器的 `start_ms/deadline_ms` 与 `server_ms` 计算时间差，用本地经过时长更新显示。收到 Turn 推送或快照显示 `can_act=true` 后，当前座位才提交操作。托管时由服务器操作。`turn` 用于操作校验，事件排序使用 `revision`。 [轮次与托管设计](DESIGN.md#6-斗地主牌桌与局末结算)

### 1.6 定海麻将协议

入桌、准备、离桌和快照使用[公共桌协议](#13-公共桌协议)。麻将专属请求如下。

| 请求 | 请求 ID → 响应 ID | 字段 | ActionAck 含义 |
| --- | --- | --- | --- |
| `DhmjDiscardRequest` | 1341 → 1005 | `turn uint64, tile int64` | 出牌已执行 |
| `DhmjRespondRequest` | 1351 → 1005 | `window_id uint64, action int64` | 本人选择已记录，窗口可能仍在等其他座位 |
| `DhmjSelfWinRequest` | 1361 → 1005 | `turn uint64` | 自摸已裁决 |
| `DhmjKongRequest` | 1371 → 1005 | `turn uint64, tile int64` | 已接受暗杠或补杠。补杠可能开启抢杠窗口 |
| `DhmjPassSelfRequest` | 1381 → 1005 | `turn uint64` | 放弃自选动作，进入出牌轮次 |
| `DhmjTrusteeRequest` | 1391 → 1005 | `enabled bool` | 本人托管已达到请求状态 |

`action` 为 1 右吃、2 中吃、3 左吃、4 直杠、5 碰、6 胡、7 过。客户端按服务器的 `turn` 或 `window_id` 提交操作。收到 Respond 的 ActionAck 后只清空原窗口的本人选项，保留已到达的新窗口选项。

#### 等待区与对局事件

下表推送均带 `table_id string`。除 `DhmjSettlementPush` 外，共用从进桌起递增的 `revision uint64`，用于[恢复场景](#13-公共桌协议)。

| 推送 | MsgID | 关键字段与应用方式 |
| --- | ---: | --- |
| `DhmjSeatPush` | 1401 | `user_id, seat, joined, ready`。首次入座者以回包快照为基线，其他在线玩家收到入座推送。首次准备也推给本人。离座时 `joined=false, ready=false` |
| `DhmjDealPush` | 1395 | `seat, dealer_seat, remaining, player_ids, hand`。名单按座位排列，`hand` 只含接收者的 13 张起手牌。先于开局补花和首摸 |
| `DhmjFlowerPush` | 1394 | `seat, remaining, flowers, from_draw, hand_count`。公开花牌及应用后暗手张数。仅本人收到逐项对应的 `replacements`，值 0 表示本项未补牌 |
| `DhmjDrawPush` | 1393 | `seat, turn, remaining`，仅摸牌者收到可选字段 `tile`。摸牌触发补花时，先应用 Flower，再用 Draw 为本人添加最终入手的普通牌 |
| `DhmjTurnPush` | 1397 | `seat` 是接收者，`active_seat` 是活动座位。下方列出轮次、窗口、时间和本人选项 |
| `DhmjDiscardPush` | 1392 | `seat, turn, tile`。turn 是本次出牌所用轮次 |
| `DhmjMeldPush` | 1398 | `seat, meld_index, meld`。索引从 0 开始，补杠在原碰位置更新。抢杠胡保留原碰 |
| `DhmjTrusteePush` | 1402 | `seat, enabled`。托管变化先于由本次托管触发的自动出牌 |
| `DhmjRoundEndPush` | 1399 | `round_end` 公布终局原因和全部赢家，一炮多响合在同一事件 |
| `DhmjSettlementPush` | 1396 | `settlement` 只含接收者的已确认回执。它独立于玩法事件序号 |

`DhmjTurnPush` 在一次推进的其他事件之后发出，描述最终生效的阶段。请求回执和推送到达时可以交错。

| Turn 字段 | 含义 |
| --- | --- |
| `phase string, turn uint64` | 阶段为 `discard`、`self`、`respond`、`finished`，turn 用于本轮操作校验 |
| `server_ms, deadline_ms int64` | 服务器时间及截止时间，终局截止时间为 0 |
| `window_id uint64, window_tile int64, rob_kong bool` | 响应窗口编号、牌值和抢杠标志，窗口外为 0 或 false |
| `offers/concealed_kongs/added_kongs int64[], can_self_win/can_discard bool` | 本人可操作项。响应使用 offers，自选提供自摸和杠候选 |

#### 快照与终局数据

| 字段组 | 客户端读法 |
| --- | --- |
| `dealer_seat, remaining` | 开局后提供，0 分别是有效庄家座位和剩余牌为零。等待区可省略 |
| `hand, hand_counts, discards, trustees` | 仅本人暗手可见，公开暗手张数、弃牌和托管状态按座位排列。`discards` 每个座位的牌放在 `tiles` |
| `seat_tiles` | 按座位排列，公开 `flowers` 和 `melds`。副露项为 `kind, source_seat, tiles`。暗杠牌值公开，来源为本人座位。补杠沿用原碰来源 |
| `operation_phase, turn, window_id` 等 | 与 Turn 推送使用相同阶段和选项。快照还带 `self_action` 表明本人是否处于自选阶段 |
| `round_end` | 与终局推送共用 `DhmjRoundEnd`。kind 为 `draw`、`discard_hu`、`self_hu`、`kong_flower` 或 `eight_flowers`。点炮、抢杠和直杠开花带 `source_seat`，流局和八花省略 `tile`，`winners` 列出每人 `seat, point` |
| `settlement` | 生成财务请求后提供 `operation_id, status`。确认后为 `committed`，带 `user_id, fee, paid, received, balance, version`。paid 和 received 仅计实际付款，fee 单列。确认前为 `pending` |

漏收个人资金回执时，可在原桌和本人座位仍保留期间读快照。回看窗口与节点换代规则见[麻将设计](DESIGN.md#10-定海麻将随机房与局末结算)。

## 2. 节点间 RPC 调用

### 2.1 地址、参数与完成语义

表中位置参数按实际 Handler 顺序列出。`U=UserID uint64`、`L=LoginID string`、`N=AccessNode string`、`A=AgentName string`、`M=Membership string`，均由服务端填写；`map` 表示 `map[string]any`，`list` 表示 `[]any`。

| 项目 | 约定 |
| --- | --- |
| 定位 | `NodeID, ServiceName, CommandID`。地址见 [nodes.yaml](../configs/nodes.yaml)。公共入口使用生成的 ServiceName，牌桌与 Agent 使用业务返回的动态名称 |
| 命令归属 | CommandID 从属于 Service，不同 Service 可重复；公开命令由各自 Service 文件生成到 `common/rpc/<service>`，维护约定见 [Go 代码规范](GO-CODE-STYLE.md#331-service-命令与共享契约)，当前入口见 [Service 契约与寻址](DESIGN.md#23-service-契约与寻址) |
| 编码 | 直接使用 GSR Cluster ValueCodec；整数为规范 int64/uint64，集合为 map/list，不额外包装内部 Protobuf |
| 调用者 | 受信任内部节点/管理工具；Cluster Source 不充当用户身份 |
| Call | 有限等待，返回结果或错误；超时后远端可能已执行，不能盲目新建身份重试 |
| Send | nil 只表示本地接纳，不代表远端执行或客户端收到；结算通过 Call 获取完成结果 |
下文表内跨节点请求默认使用 Call。对 Agent 的推送和旧登录通知使用 Send。

### 2.2 login：认证与凭据

Node 为 `login`，入口见 [AuthService](../nodes/login/authservice.go)、[TokenService](../nodes/login/tokenservice.go)，共享命令分别见 [Auth 契约](../common/rpc/auth/commands.gen.go)、[Token 契约](../common/rpc/token/commands.gen.go)。

| Service | Command 常量 | CommandID | 调用方与方式 | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- | --- |
| `auth` | `AuthenticateCommand` | 1 | Agent，Cluster Call | `username string, password string` | map 含 `user_id uint64`、`access_token string`、`expires_at_ms int64` |
| `token` | `VerifyCommand` | 2 | Agent，Cluster Call | `access_token string` | `user_id uint64` |
| `token` | `RevokeCommand` | 3 | 受控 RPC，当前由测试调用 | `access_token string` | 删除时返回 true，缺失时返回 false |

签发由 Auth [本地 Call](#31-login-签发-token) 完成。账号不存在和密码错误统一返回 `login.invalid_credentials`，Token 无效返回 `auth.invalid_token`。撤销 Token 影响后续登录，已经绑定的会话沿用当前 LoginID。

### 2.3 Online 登录与房间准入

目标 NodeID 和 ServiceName 均为 `online`。本节命令见 [Online 共享契约](../common/rpc/online/commands.gen.go)。 [登录位置 Handler](../nodes/online/onlineservice.go) · [占用与租约实现](../nodes/online/gameclaims.go)

#### 登录位置

| Command | CommandID | 调用方 | 顺序参数 | 成功结果 |
| --- | ---: | --- | --- | --- |
| `BindCommand` | 1 | Access Agent | `U, L, N, A` | 被替换的位置。首次绑定或同一 LoginID 重复提交同一地址返回 nil |
| `LookupCommand` | 2 | 游戏节点 | `U` | 当前位置，无记录返回 nil |
| `UnbindCommand` | 3 | Access Agent | `U, L` | LoginID 匹配时删除位置并返回 true，其余返回 false |

位置 map 含 `login_id/access_node/agent_name string`。同一 LoginID 提交不同地址返回 `online.login_id_conflict`。Unbind 通常用 Call，Bind 结果未知时按本次 LoginID 尝试用 Send 清理。新登录接管、断线与重启见[登录设计](DESIGN.md#33-失败替换与断线)。

#### 账号占用

| Command | CommandID | 调用方 | 顺序参数 | 成功结果 |
| --- | ---: | --- | --- | --- |
| `ClaimRoomGameCommand` | 11 | Access Agent 普通入桌 | `U, L, game, roomID, claimID string` | 优先返回有效原占用，否则按指定房或默认房申请占用 |
| `GetGameCommand` | 4 | Access 查询登录提示或恢复，游戏节点核对占用 | `U, L` | 当前占用，无有效占用返回 nil |
| `ReleaseGameCommand` | 6 | 游戏节点回收占用，或 Access 清理本次入桌候选 | `U, game, gameNode, claimID string` | 完整匹配才删除并返回 true，其余返回 false。允许离线清理 |

占用 map 含 `game/game_node/claim_id/instance_id/room_id string`。查询与申请校验当前 LoginID，过期登录返回 `online.stale_login`，实例失效时清掉旧占用。新占用只分配给所选房间当前接客且租约有效的节点，否则返回 `online.room_unavailable`。滚服后的旧占用仍按原节点和实例恢复。

Access 为普通入桌生成候选 ClaimID。申请结果未知或回包异常时，Access 在转发入桌前，先按本次 ID 查询候选占用及其实际节点，再尽力条件释放。恢复结果如何转换成客户端回包见[公共桌协议](#13-公共桌协议)。

### 2.4 节点租约与房间滚服

#### Online 租约与接客分配

以下命令仍 Call `online` 节点的 `online` Service。运维先预检目标，再提交目标实例和房间修订号。 [房间分配 Handler](../nodes/online/gamerooms.go) · [控制台操作](../nodes/online/README.md#滚服控制台)

| Command | CommandID | 调用方 | 顺序参数 | 成功结果 |
| --- | ---: | --- | --- | --- |
| `StartGameNodeCommand` | 7 | 游戏节点启动方 | `gameNode, roomID, instanceID, stoppedInstanceID string` | 剩余租约毫秒 `int64`，0 表示未取得。首次取得时绑定房号。确认旧进程退出且实例匹配时可立即换代。仍有效的同实例重提返回剩余时间 |
| `RenewGameNodeCommand` | 8 | 当前游戏实例 | `gameNode, instanceID string` | 续期后的租期毫秒 `int64`，0 表示无法续约 |
| `GetRoomNodeCommand` | 9 | 游戏节点、运维 | `game, roomID string` | `game_node string, revision uint64`。有待确认的旧实例时附 `previous_node/previous_instance_id string`。未分配接客节点时返回 nil |
| `SwitchReadyRoomNodeCommand` | 12 | 运维 | `game, roomID, gameNode, instanceID string, expectedRevision uint64, operator string` | 原子更新分配及最近切换记录，返回 `revision uint64`。首次开房用修订号 0 |
| `GetRoomRolloutCommand` | 13 | 运维 | `game, roomID string` | 最近一次切换记录，没有则返回 nil |
| `ConfirmRoomDrainCommand` | 14 | 旧游戏实例 | `game, roomID, previousNode, previousInstanceID string, revision uint64` | 首次排空确认的 Unix 毫秒。同次切换同身份重试返回原时间，首次确认要求原租约有效 |

切换记录带 `game_node/instance_id/previous_node/previous_instance_id/operator string`、`revision uint64` 和 `switched_at_ms int64`。已确认时有 `drained_at_ms int64`，旧节点存在但排空未确认时有 `previous_lease_active bool`。记录中的实例是切换当时的实例。

| 条件 | 返回与处理 |
| --- | --- |
| 房号归属其他游戏，或 NodeID 已归属另一房 | 分别为 `online.room_game_mismatch`、`online.game_node_room_mismatch` |
| 房间修订号已变更，或目标实例已变更 | 分别为 `online.room_route_changed`、`online.room_target_changed`。刷新并重新预检 |
| 目标无有效租约 | `online.game_node_unavailable`。核对目标启动状态 |
| 上一轮原租约仍有效且排空未确认 | `online.room_drain_pending`，控制台返回 HTTP 409 |
| 提交排空确认的节点或实例与记录不匹配 | `online.room_drain_source_changed` |

修订号和目标租约校验通过后，重复指定当前接客节点返回当前修订号并保留原记录。切换结果未知时用 `GetRoomNodeCommand` 和 `GetRoomRolloutCommand` 核对。 [同房滚服边界](DESIGN.md#41-同房间滚服)

#### 游戏节点房间运维

Online 控制台和斗地主运维命令按目标 NodeID Call 公共 `room` 名称。各游戏的 `room` 与房间业务名指向同一个 Service，公共常量见 [gamenode/room.go](../common/gamenode/room.go)。

| Command | CommandID | 顺序参数 | 成功结果 |
| --- | ---: | --- | --- |
| `CheckRoomTargetCommand` | 12 | `roomID string` | 核对房号、租约和目标就绪状态后，返回 `instanceID string` |
| `GetRoomStatusCommand` | 13 | `roomID string` | `game/room_id/game_node/instance_id/mode string`、`lease_deadline_ms int64`、`waiting_tables/playing_tables/settling_tables/cleaning_tables uint64`。地鼠另带 `pending_hits/held_claims uint64` |

### 2.5 mole：进入与桌内操作

Access 按 Online 占用返回的实际 NodeID 调用 [房间服务](../nodes/mole/roomservice.go) 和 [MoleService](../nodes/mole/moleservice.go)。共享常量见 [房间服务契约](../common/rpc/moleentry/commands.gen.go)与 [Mole 契约](../common/rpc/mole/commands.gen.go)。表中的 `tableID string` 对应快照字段 `table_id`，随业务参数传给 MoleService。

| Service | Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- |
| `mole-entry` | `MoleEnterGameCommand` | 2 | `U, L, N, A, claimID string, resumeOnly bool` | 核对当前登录和 Access 已申请的账号占用，返回地鼠快照和 `silver`。`true` 只接管仍在桌的原成员，不选新桌 |
| `mole-entry` | `MoleLeaveGameCommand` | 3 | `U, L, claimID string` | true 表示已离桌。有本人命中待入账时保留原占用，待结清后由后台条件释放。无待入账时，确认原占用已释放或已不存在才返回 true |
| `mole` | `MoleHitCommand` | 2 | `U, L, tableID string, actionID string, spawnSeq uint64, hole int64` | Hit 字段 map。accepted 附 `balance/available int64, revision uint64`，已拒绝原记录可无余额 |
| `mole` | `MoleSnapshotCommand` | 3 | `U, L, tableID string` | 快照 map，`players` 为桌成员。Access 转成公共快照和地鼠场景 |

断线清理沿原节点和 ClaimID 调用 `MoleLeaveGameCommand`。未确认入桌也可用这组参数清理。

房间服务核对原占用、实际节点、当前进程 `instance_id` 及配置的房间。占用不匹配返回 `mole.game_claim_mismatch`，本地租约失效返回 `mole.lease_expired`。原座已离开但本人结算或占用释放待确认时，恢复返回 `mole.settlement_pending`。`mole.original_table_gone` 表示确认没有原成员且原占用已释放或已不存在。排空时新入桌和新命中可返回 `mole.room_unavailable`。

内部余额视图字段为 `balance/confirmed_balance/available int64`、`version/revision uint64`；access 在 C/S 边界把 confirmed_balance/version 转成 ConfirmedSilver。只有 MoleService 明确返回 `mole.balance_required`，房间服务才调用 `settlementread.GetBalanceCommand`；已有内存账不接受查询结果覆盖。

记录保留期间，同 LoginID、ActionID 和目标重提返回原结果，内容不同返回 `mole.conflict`。财务 OperationID 沿用 HitID。

受控验收可 Call `mole` 的 `MoleBalanceCommand`（9，`U` → 余额视图）、`MolePoolCommand`（10，无参数 → 确认统计）、`MoleOperationStatusCommand`（11，`U, hitID string` → 状态 map 或 nil）。 [地鼠账务与恢复](DESIGN.md#5-地鼠即时玩法与后台入账)

### 2.6 landlord：凑桌与牌桌操作

表中的跨节点请求由 Access Agent 向 Online 占用返回的 `game_node` 发起 Call。入口见[房间服务](../nodes/landlord/roomservice.go)与[牌桌](../nodes/landlord/attackservice.go)。

共享命令分别见[房间服务契约](../common/rpc/landlord/commands.gen.go)和[AttackService 契约](../common/rpc/landlordattack/commands.gen.go)。房间服务使用固定 ServiceName `landlord`。Resolve 返回业务 `table_id` 及本桌的 `service_name`，Access 用前者校验快照和推送，用后者直接调用牌桌。各 Handler 的来源限制仍按实际接线执行。

| Service | Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- |
| `landlord` | `ResolveCommand` | 1 | `U, L` | map 含 `table_id`、`service_name`、`membership`（均为 string），预留有效 30 秒。重试生成新 Membership 并更新期限 |
| `landlord` | `ResumeCommand` | 7 | `U, L, claimID string` | 仅为原桌刷新 Membership，返回同 Resolve 的路由 map |
| `landlord` | `DiscardCommand` | 5 | `tableID string` | 确认桌已消失后清理路由。Agent 按原入桌模式再查目录。无业务结果 |
| `ServiceName` | `TableJoinGameCommand` | 10 | `U, L, N, A, M, claimID string, resumeOnly bool` | 核对 Online、入座凭据和占用，返回本人快照。`true` 只恢复实际座位并交接操作权；`false` 用于以新占用首次入桌 |
| `ServiceName` | `TableReadyCommand` | 2 | `U, L` | true。准入余额至少 20，无资金冻结。失败保持原桌状态，发牌后再 Ready 返回 busy |
| `ServiceName` | `TableBidCommand` | 6 | `U, L, turn uint64, yes bool` | true，已接纳叫或不叫 |
| `ServiceName` | `TableRobCommand` | 7 | `U, L, turn uint64, yes bool` | true，已接纳抢或不抢 |
| `ServiceName` | `TablePlayCommand` | 3 | `U, L, turn uint64, cards list`，元素为 int64 | true，已接纳出牌。空列表表示不出 |
| `ServiceName` | `TableTrusteeCommand` | 9 | `U, L, enabled bool` | true 表示已达到请求的托管状态。状态变化时广播 Trustee |
| `ServiceName` | `TableSnapshotCommand` | 4 | `U, L` | 本人桌快照 |
| `ServiceName` | `TableLeaveCommand` | 5 | `U, L` | 本桌接纳离开或已无该用户时返回 true。局中离开会开启托管并保留座位。同一用户在桌但 LoginID 不匹配时返回 stale_login。客户端切换规则见[公共桌协议](#13-公共桌协议)，服务端回收边界见[设计](DESIGN.md#63-重试清理与恢复) |

排空后新的 Resolve 或开局返回 `landlord.room_unavailable`。本地租约失效返回 `landlord.lease_expired`。 [斗地主牌桌排空](DESIGN.md#64-斗地主牌桌排空)

Access 核对 Join 和 Snapshot 的 `table_id`，再转换为公共快照。目标明确消失时才走 Discard。普通入桌可重新解析桌，恢复请求继续核对原座。 [本地协作](#33-牌类房间服务与牌桌)

Join 失败仍可能伴随旧成员回收的更新推送；该推送不代表本次进入成功，Call 继续返回原错误。成功 Join 广播入座事件，回收通知规则见[设计](DESIGN.md#63-重试清理与恢复)。

走账号占用时，`landlord.game_claim_mismatch` 表示请求与当前占用不一致。仅恢复请求可返回 `landlord.original_table_gone`：目录已无原桌，或原桌确认只有预留且原占用已清理。客户端收到 `original_table_gone` 后可另发普通入桌。

### 2.7 dhmj：定海麻将凑桌与牌桌操作

[comDhmj](../nodes/access/comdhmj.go) 从账号占用取得实际 NodeID，向该节点的 `dhmj` 房间服务获取桌号、服务名和入座凭据，再直呼本桌。入座时核对 Online 占用的节点、房间和进程实例。客户端通过桌号识别同桌场景。命令定义见[房间服务契约](../common/rpc/dhmj/commands.gen.go)和[牌桌契约](../common/rpc/dhmjattack/commands.gen.go)。

| Service | Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- |
| `dhmj` | `ResolveCommand` | 1 | `U, L` | `table_id, service_name, membership`，均为字符串。有原桌则保留原桌地址，否则预留等待桌空位 |
| `dhmj` | `ResumeCommand` | 7 | `U, L, claimID string` | 只为原桌刷新 Membership，返回同 Resolve 的路由 map |
| `dhmj` | `DiscardCommand` | 2 | `tableID string` | 确认目标牌桌已消失后清理目录记录 |
| 本桌服务名 | `TableJoinGameCommand` | 12 | `U, L, N, A, M, claimID string, resumeOnly bool` | 核对 Online、入座凭据和占用，返回本人快照。`true` 只恢复原座；`false` 用于以新占用首次入桌 |
| 本桌服务名 | `TableReadyCommand` | 9 | `U, L` | true。钱包至少 3000，四人准备后开局 |
| 本桌服务名 | `TableSnapshotCommand` | 1 | `U, L` | 本人快照 |
| 本桌服务名 | `TableLeaveCommand` | 10 | `U, L` | true。等待中或结算已确认时释放在线座位。局中离开立即取消本次登录的操作权，保留原座并托管 |
| 本桌服务名 | `TableDiscardCommand` | 2 | `U, L, turn uint64, tile int64` | true。当前座位出牌 |
| 本桌服务名 | `TableRespondCommand` | 3 | `U, L, windowID uint64, action int64` | true。提交对当前窗口的选择，裁决可能仍在等待其他座位 |
| 本桌服务名 | `TableSelfWinCommand` | 4 | `U, L, turn uint64` | true。确认自摸 |
| 本桌服务名 | `TableKongCommand` | 5 | `U, L, turn uint64, tile int64` | true。暗杠或发起补杠，补杠可能开启抢杠窗口 |
| 本桌服务名 | `TablePassSelfCommand` | 6 | `U, L, turn uint64` | true。放弃当前自选动作，进入出牌轮次 |
| 本桌服务名 | `TableTrusteeCommand` | 7 | `U, L, enabled bool` | true。设置托管状态 |

Access 校验 `table_id` 后转为[麻将客户端快照](#快照与终局数据)。RPC 的 `discards` 是按座位排列的牌列表，Access 将每座包装为 Protobuf 的 `DhmjDiscards.tiles`。

新 Resolve 或开局遇到排空返回 `dhmj.room_unavailable`，租约失效返回 `dhmj.lease_expired`。占用 ID、房间、节点或实例不匹配返回 `dhmj.game_claim_mismatch`。仅恢复时确认原座消失且原占用已清理，返回 `dhmj.original_table_gone`。 [本地协作](#33-牌类房间服务与牌桌) · [重登期限](DESIGN.md#10-定海麻将随机房与局末结算)

### 2.8 通用银子结算接口

默认目标 NodeID 为 `settlement`。地鼠和斗地主可通过 `settlement_node` 指定目标，麻将使用默认目标。读写各用自己的生成包，按 `Call(ctx, nodeID, ServiceName, CommandID, args...)` 传入池名、命令常量和顺序参数。

#### 写池 `settlement-write`

调用方引用 [`settlementwrite`](../common/rpc/settlementwrite/commands.gen.go)，服务端入口见[写池 Handler](../nodes/settlement/settlementwriteservice.go)。每个写命令接收一个 `map[string]any` 请求，字段见下方的写请求结构。

| Command 常量 | CommandID | 调用场景 | 顺序参数 | 完成结果 |
| --- | ---: | --- | --- | --- |
| `SettleBatchCommand` | 1 | 地鼠归批入账 | Batch 请求 | 完整回执或错误，各笔单人操作分别判定 |
| `SettleSingleCommand` | 6 | 单笔单人入账 | Single 请求 | 完整回执或错误，包含一笔单人操作的结果 |
| `SettleEqualGroupCommand` | 7 | 斗地主终局 | EqualGroup 请求 | 输方各自封顶、赢家均分，返回每人的实际扣返和余额 |
| `SettleTransferGroupCommand` | 8 | 按付款明细结算 | TransferGroup 请求 | 按付款明细比例封顶，返回实际付款、每人实际扣返和余额 |
| `SettleTransferGroupWithFeesCommand` | 9 | 定海麻将终局 | TransferGroupWithFees 请求 | 同一事务先扣全员手续费，再按付款明细封顶，回执单列实扣手续费 |

#### 读池 `settlement-read`

调用方引用 [`settlementread`](../common/rpc/settlementread/commands.gen.go)，服务端入口见[读池 Handler](../nodes/settlement/settlementreadservice.go)。正常入账直接调用写池，批次和单笔操作查询用于受控验收与问题核对。

| Command 常量 | CommandID | 调用场景 | 顺序参数 | 完成结果 |
| --- | ---: | --- | --- | --- |
| `GetBatchCommand` | 2 | 受控查询批次 | `batchID string` | 原回执，缺失时返回 `nil` |
| `GetOperationCommand` | 3 | 受控查询单笔操作 | `userID uint64, operationID string` | OperationResult，操作不存在或该用户未参与时返回 `nil` |
| `GetBalanceCommand` | 4 | 游戏准入、初始化或受控查询 | `userID uint64` | map 含 `user_id uint64`、`amount int64`、`version uint64`，钱包缺失时报错 |

#### 写请求结构

所有顶层字段必须按下表完整提供，不接受额外字段；version 的类型和值固定为 `uint64(2)`。

| 对象 | 字段 | 说明 |
| --- | --- | --- |
| Batch 请求 | `version uint64, batch_id string, operations list` | operations 为 1～500 笔独立单人操作，保持顺序；每项不带 version |
| Single 请求 | `version uint64` + 单人操作的所有字段 | 一笔单人操作 |
| 单人操作 | `operation_id/business/business_ref string, user_id uint64, items list, detail map` | items 1～512 项，不重复携带 user_id |
| 单人明细 item | `reason string, debit int64, credit int64` | Debit/Credit 均非负，按完整 Debit 检查能力 |
| EqualGroup 请求 | `version uint64, operation_id/business/business_ref string, changes list, detail map` | 一笔多人整体操作，2～64 名不同参与用户，每人一条 change |
| 多人明细 change | `user_id uint64, reason string, debit int64, credit int64` | 输家正 Debit、赢家零 Debit；具体均分约束见下文 |
| TransferGroup 请求 | `version uint64, operation_id/business/business_ref string, transfers list, detail map` | 一笔多人操作；每项为 `from_user_id uint64, to_user_id uint64, amount int64` |
| TransferGroupWithFees 请求 | TransferGroup 的全部字段 + `fees list` | 每项为 `user_id uint64, amount int64`，列出全部 2～64 名参与者，每人一项，金额可为 0 |

地鼠每锤一个单人 Operation，items 保留 `hammer_cost` 和 `hammer_reward`。斗地主每局一个 EqualGroup，changes 使用 `game_win_loss`。

各 Group 命令按以下规则计算扣返。

- `SettleEqualGroupCommand` 每人接收一条 change。正 Debit 表示输家且 Credit 必须为 0，Debit 为 0 的条目表示赢家（理论 Credit 可为 0，非参与者不应列入）。至少一输一赢，理论总扣款等于总返还。赢家理论 Credit 按理论奖池均分，余数按赢家 UserID 从大到小分配。每个输家按事务内余额独立封顶，实际扣款合计重新均分赢家，余数采用相同顺序。余额不足不由其他输家补足。
- `SettleTransferGroupCommand` 接收 1～512 条 `transfers`，不同付款人与收款人均为非零 UserID，amount 为正，每对付款人和收款人最多一条，全部参与者为 2～64 人。每位付款人按事务开始时的钱包余额独立封顶，实付款按原应付比例向下取整，余数按收款 UserID 从大到小分配。同组收入不能提前用于付款。请求明细顺序不影响身份，实际明细按付款、收款 UserID 升序返回。
- `SettleTransferGroupWithFeesCommand` 按应收手续费与事务内锁定余额的较小值扣费，再用剩余余额按上一条规则分配。同组入账不能抵付手续费或本组付款。付款双方都必须列在 `fees` 中，仅收手续费时可传空 `transfers`。费用按 UserID 升序返回。
- 牌局实际付款合计等于返还合计。带手续费结算的总实扣等于牌局实付与手续费之和。所有人实际扣返均为零时仍返回 committed，钱包余额和版本不变。每个发生实际扣款或返还的钱包版本增加一次。余额、版本或请求金额溢出返回错误并回滚，不保存财务终态。

| 校验项 | 约束 |
| --- | --- |
| 身份与分类 | OperationID、BatchID、business、business_ref 为 1～128 字节可见 ASCII；同批 OperationID 不重复；business 不接受 wallet_init |
| reason | 1～64 字节小写字母、数字或下划线，是资金分类，不等于回执失败原因 |
| 金额 | int64 最小银子单位，非负；参与者、明细汇总、余额和版本均检查溢出；返还不能抵付本笔完整扣款 |
| 请求大小 | 整个写请求 JSON 不超过 256KiB |
| detail | map，允许空；JSON 不超过 64KiB、嵌套深度不超过 8、节点检查不超过 2,048 项；仅有界 map/list、UTF-8 string、bool、nil、int64/uint64，不接受浮点或 Go 对象 |

#### 回执与幂等

| 对象 | 字段 | 使用约定 |
| --- | --- | --- |
| Receipt | `batch_id string, results list, balances list` | Single/Group 同样返回此结构，results 只有一项 |
| OperationResult | `operation_id/status/reason/origin_batch string` | status 为 committed/rejected；origin_batch 为首次保存该操作的批次 |
| Group 的 OperationResult | 基础字段 + `actual_changes list`。按付款明细结算增加 `actual_transfers list`，带手续费结算再增加 `actual_fees list` | `actual_changes` 每项为 `user_id uint64, debit/credit int64`。实际付款和费用沿用请求字段，amount 可以为 0。带手续费结算的 debit 含手续费，减去该用户的 `actual_fees.amount` 即为牌局实付 |
| balances 项 | `user_id uint64, amount int64, version uint64` | 本次提交后的余额；原批次重提返回原历史回执，不能覆盖调用方较新的版本 |

Call 成功返回回执后，财务结果仍看每项 status。`SettleBatchCommand` 和 `SettleSingleCommand` 的 rejected reason 为 insufficient_silver、balance_overflow 或 version_overflow，committed 时为空。三种 Group 命令对余额不足采用封顶，成功结果为 committed，其余额或版本溢出返回错误，不写入 rejected。`GetOperationCommand` 仅返回基本 OperationResult。

OperationID 是全局财务身份，BatchID 是提交身份。同身份同内容复用原终态，不重复扣返；不同内容或切换接口策略报 identity_conflict。将规范化内部结构编码为 JSON，再计算 SHA-256 摘要。单人及均分明细按 UserID、Reason、Debit、Credit 排序但不合并，批次操作保留原顺序。付款明细按付款、收款 UserID 排序，费用按 UserID 排序。Single、均分、付款明细、付款明细加手续费的内部 BatchID 分别使用 `single-`、`group-equal-`、`group-transfer-`、`group-transfer-fees-` 加 OperationID 的 SHA-256 十六进制。

GSR 从指定池中选择成员并通过 Call 返回结果。写入结果未知时，用原 ID 和内容重试写命令。钱包由独立管理入口初始化。 [执行边界](DESIGN.md#71-入口与执行边界) · [Call 与 SQL 的等待预算](DESIGN.md#72-调用与超时) · [钱包初始化](DESIGN.md#74-持久化表与初始化)

### 2.9 回调 access：快照、校正与旧登录替换

目标为玩家的 `AccessNode / AgentName`，使用 Cluster.Send。动态 Agent 先核对 LoginID，游戏组件再核对桌和回包中的必要身份。 [Agent 契约](../common/rpc/accessagent/commands.gen.go) · [实际 Handler 注册](../nodes/access/agent_handlers.go)

| 来源 | Command 常量 | CommandID | 顺序参数 | 接收行为 | C/S MsgID |
| --- | --- | ---: | --- | --- | --- |
| 新登录 Agent | `ReplacedCommand` | 101 | `oldLoginID string` | 旧 Agent 仅在 LoginID 匹配时清理游戏、条件解绑并退出 | 关闭旧连接，无专用业务响应 |
| mole | `MoleSnapshotPushCommand` | 100 | `L, snapshot map` | 核对当前桌，推送本人快照 | 1061 |
| mole | `MoleBalanceCorrectionPushCommand` | 102 | `L, balance map`，含 `table_id string` | 核对当前登录和桌号，推送绝对余额 | 1062 |
| landlord | `LandlordSeatPushCommand` | 111 | `L, event map` | 核对当前桌，转发坐下、准备取消或离座 | 1191 |
| landlord | `LandlordReadyPushCommand` | 112 | `L, event map` | 转发准备事件 | 1192 |
| landlord | `LandlordDealPushCommand` | 113 | `L, event map` | 转发本人的发牌 | 1193 |
| landlord | `LandlordBidPushCommand` | 114 | `L, event map` | 转发叫抢事件 | 1194 |
| landlord | `LandlordPlayPushCommand` | 115 | `L, event map` | 转发出牌事件 | 1195 |
| landlord | `LandlordSettlementPushCommand` | 116 | `L, event map` | 转发本人的结算回执 | 1196 |
| landlord | `LandlordTrusteePushCommand` | 117 | `L, event map` | 转发托管状态和操作时间 | 1197 |
| landlord | `LandlordTurnPushCommand` | 118 | `L, event map` | 转发动画结束后的轮次开放 | 1198 |
| dhmj | `DhmjSettlementPushCommand` | 119 | `L, payload map`，含 `table_id string, settlement map` | 核对当前登录、牌桌和回执 UserID，再转发 committed 回执 | 1396 |
| dhmj | `DhmjDiscardPushCommand` | 120 | `L, payload map`，含 `table_id, revision, seat, turn, tile` | 核对当前登录和牌桌，校验出牌字段并转发 | 1392 |
| dhmj | `DhmjDrawPushCommand` | 121 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，按接收座位控制 `tile` | 1393 |
| dhmj | `DhmjFlowerPushCommand` | 122 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，按接收座位控制 `replacements` | 1394 |
| dhmj | `DhmjDealPushCommand` | 123 | `L, payload map`，字段同 C/S | 核对当前登录、牌桌、接收座位和名单中的本人身份，再转发本人起手牌 | 1395 |
| dhmj | `DhmjTurnPushCommand` | 124 | `L, payload map`，字段同 C/S | 核对当前登录、牌桌和接收座位，拒绝阶段或本人选项不一致的消息 | 1397 |
| dhmj | `DhmjMeldPushCommand` | 125 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，转发生效的副露 | 1398 |
| dhmj | `DhmjRoundEndPushCommand` | 126 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，转发完整终局裁决 | 1399 |
| dhmj | `DhmjSeatPushCommand` | 127 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，转发进桌、准备或离桌变化 | 1401 |
| dhmj | `DhmjTrusteePushCommand` | 128 | `L, payload map`，字段同 C/S | 核对当前登录和牌桌，转发变更座位的托管状态 | 1402 |

游戏节点在确认有效结算回执后按各自流程推送与清理。客户端收包确认不参与账务提交。

### 2.10 调用失败与恢复

这里只列改变调用方下一步的错误。客户端回包见[错误与连接关闭](#错误与连接关闭)，房间运维错误见[节点租约与房间滚服](#24-节点租约与房间滚服)。

| 场景 | 错误或结果 | 调用方处理 |
| --- | --- | --- |
| 入桌被明确拒绝 | Domain 拒绝、邮箱满或目标明确消失 | 返回当前请求错误。目标消失时按该游戏的入口规则清理或查原座 |
| 入桌结果未知或回包无效 | 超时、取消、链路故障、未分类 Handler 失败或 `access.invalid_backend_reply` | Access 封闭后续请求，尝试写出安全错误后关闭连接，再按已知地址尽力清理。 [失败边界](DESIGN.md#33-失败替换与断线) |
| 旧登录动作 | `online.stale_login` 或各游戏的 `stale_login` | 使用当前登录恢复原座。迟到的清理沿用原登录身份 |
| 结算暂时无法完成或结果未知 | `settlement.store_unavailable`、`runtime.mailbox_full`、超时或回执不完整 | 游戏保留同一 ID 和请求内容，退避后重提写入。有效回执已确认时继续交付和清理 |
| 结算请求或接线需修正 | `settlement.invalid_request`、`settlement.identity_conflict`、`settlement.wallet_not_found`、`settlement.balance_overflow`、`settlement.version_overflow`、`runtime.unknown_command`、`runtime.invalid_command_arguments` | 游戏保留原请求并暂停自动重试。Batch/Single 回执中单笔 `rejected` 属于已确认结果 |

## 3. 节点内协作

以下调用发生在同一 Runtime。参数使用 Go 值，表中的 Call 等待 Handler 结果，Send 提交到目标邮箱。定时器的周期和状态归属见 [DESIGN.md](DESIGN.md)。

### 3.1 Login 签发 Token

| 调用方 → 服务 | 本地命令 | CommandID | 方式 | 顺序参数 | 结果 |
| --- | --- | ---: | --- | --- | --- |
| Auth → `token` | `issueCommand` | 1 | Call | `U` | map 含 `user_id uint64, access_token string, expires_at_ms int64` |

### 3.2 地鼠入桌、批次与回收

| 调用方 → 服务 | 本地命令 | CommandID | 方式 | 顺序参数 | 结果或动作 |
| --- | --- | ---: | --- | --- | --- |
| 房间服务 → `mole` | `moleJoinTableCommand` | 1 | Call | `U, L, N, A, seed map, claimID string, resumeOnly bool` | 返回快照及 silver。缺内存账且 seed 为 nil 时回 `mole.balance_required`，本次保持原状态。seed 含 `amount int64, version uint64` |
| 房间服务 → `mole` | `moleLeaveGameLocalCommand` | 13 | Call | `U, L, claimID string` | 处理离桌。返回值表示该占用是否可立即释放，false 且无错误时由后台结清后释放 |
| Pulse → `mole` | `moleTickCommand` | 5 | Send | 无 | 归批并推进到期刷新、排空和待释放占用 |
| MoleService → 自身 | `moleRefreshCommand` | 12 | Send | 无 | 续跑剩余到期刷新，仅接收自身消息 |
| MoleService → `mole-submission` | `submissionBatchCommand` | 1 | Send | `batch moleBatch` | 保存并提交原批次 |
| Pulse → `mole-submission` | `submissionTickCommand` | 2 | Send | 无 | 推进恢复、重试和回执交付 |
| Submission → `mole` | `moleInitAccountingCommand` | 6 | Send | `pool molePool, sequence uint64` | 安装恢复后的统计基线 |
| Submission → `mole` | `moleSettlementReceiptCommand` | 7 | Send | `receipt batchReceipt` | 应用回执并校正余额 |
| Submission 或 Pulse → `mole` | `molePauseCommand` | 8 | Send | 无 | 暂停新记账 |
| MoleService → 房间服务 | `moleReleaseSettledClaimsCommand` | 4 | Send | `claims []moleClaim` | 对已结清的占用调用 Online 条件释放 |
| 房间服务 → `mole` | `moleClaimsReleasedCommand` | 14 | Send | `claims []moleClaim` | 清理本地匹配的待释放记录 |
| MainService → MoleService、Submission | `moleLeaseUpdateCommand` | 20 | Call | `deadline time.Time` | 更新本地租约截止时间，验证来源为租约 owner |
| MainService → 房间服务 | `moleRefreshRoomCommand` | 5 | Call | 无 | 刷新房间分配，达到排空条件时返回修订号，否则为 0 |
| 房间服务 → `mole` | `moleRoomProgressCommand` | 15 | Call | `beginDrain bool` | 读桌数、待确认命中、待释放占用和就绪状态，按参数进入排空 |

[MoleService](../nodes/mole/moleservice.go) · [批次提交](../nodes/mole/molesubmissionservice.go) · [结清回收](../nodes/mole/moleclaimrelease.go) · [地鼠排空](DESIGN.md#55-地鼠排空)

### 3.3 牌类房间服务与牌桌

房间服务核对本地来源。座位与桌阶段相关命令按登记的桌 ServiceID 校验，房间分配和续约更新由 MainService 发起。

| 调用方 → 服务 | 命令与编号 | 方式 | 顺序参数 | 结果或动作 |
| --- | --- | --- | --- | --- |
| 牌桌 → 房间服务 | 两款 `checkRouteCommand` 3 | Call | `U, L, tableID string, M` | 当前座位路由匹配且预留有效时返回 true |
| 斗地主牌桌 → 房间服务 | `checkRoundStartCommand` 11 | Call | `tableID string` | 开局前核对可接客 |
| 斗地主牌桌 → 房间服务 | `sealCommand` 4 | Send | `tableID string, sealed bool` | 根据 sealed 标记更新选桌资格 |
| 麻将牌桌 → 房间服务 | `sealCommand` 4 | Call | `tableID string` | 同一次调用确认可接客并封桌 |
| 斗地主牌桌 → 房间服务 | `releaseCommand` 2 | Call | `U, L, tableID string, M, waiting bool` | true 表示可以移除原成员，出现新预留时保留原座 |
| 麻将牌桌 → 房间服务 | `releaseCommand` 5 | Call | `U, L, tableID string, M` | 匹配原成员时释放路由。返回 true 表示已释放或原路由已无 |
| 牌桌 → 房间服务 | 两款 `reconcileReservationsCommand` 6 | Call | `tableID string, members [N]table.Member, stage table.Stage`。斗地主 N=3，麻将 N=4，空位 UserID 为 0 | 同步真实成员和桌阶段，返回是否仍占位、租约截止时间和排空标志 |
| 斗地主牌桌 → 房间服务 | `readNodeLeaseCommand` 9 | Call | 无 | 本地租约截止时间 |
| MainService → 房间服务 | 两款 `updateNodeLeaseCommand` 8 | Call | `deadline time.Time` | 更新本地租约截止时间 |
| MainService → 房间服务 | 两款 `refreshRoomRouteCommand` 10 | Call | 无 | 刷新分配，所有桌确认清理并退出后返回排空修订号，否则为 0 |
| Pulse 或房间服务 → 牌桌 | 斗地主 `tableTickCommand` 8，麻将 `tableTickCommand` 11 | Send | 无 | 推进时钟、结算和座位回收。斗地主要求非零本地来源，麻将核对 Pulse 或房间服务的 ServiceID |

[斗地主房间服务](../nodes/landlord/roomservice.go) · [麻将房间服务](../nodes/dhmj/roomservice.go)

## 4. 主要调用链

### 4.1 认证、登录与旧连接替换

```text
PasswordAuth → Agent Call auth.AuthenticateCommand
  → 校验账号与密码 → 本地 Call issueCommand → 返回 Token

Login(Token) → Agent Call token.VerifyCommand → 生成新 LoginID
  → Call online.BindCommand → 若有旧位置，Send ReplacedCommand(oldLoginID)
  → Call online.GetGameCommand → 返回 user_id 与可选 resume_game

旧 Agent 验证 oldLoginID → 尽力离桌 → Call online.UnbindCommand → Exit，由 OnStop 关闭连接
```

### 4.2 地鼠入桌、命中与批次入账

```text
EnterTable → Agent 取得或核对 Online 占用 → Call moleentry.MoleEnterGameCommand
  → 房间服务本地 Call moleJoinTableCommand
  → 缺余额时 Call settlementread.GetBalanceCommand，带余额重试入桌
  → 返回本人快照与余额基线

Hit → Agent Call mole.MoleHitCommand → HitResponse 返回即时结果

MoleService 本地 Send submissionBatchCommand → Submission 保存原批次至 Redis
  → Call settlementwrite.SettleBatchCommand → 完成 Redis 检查点
  → 本地 Send moleSettlementReceiptCommand → MoleService 应用回执
  → 显示余额变化时 Send MoleBalanceCorrectionPushCommand → 客户端收到 BalancePush
```

### 4.3 斗地主入桌、出牌与结算

```text
EnterTable → Agent 取得或核对 Online 占用
  → Call landlord.ResolveCommand 或 landlord.ResumeCommand
  → 按 service_name Call landlordattack.TableJoinGameCommand → 本人快照

Play → Agent Call landlordattack.TablePlayCommand → 本桌广播出牌
  → 最后一手保存原 OperationID，再 Call settlementwrite.SettleEqualGroupCommand
  → 确认后 Send LandlordSettlementPushCommand，随后清理 Redis 待记录
  → 本次尝试后返回 ActionAck，待确认结算由 Pulse 继续处理
```

### 4.4 定海麻将终局与个人回执

```text
EnterTable → Call dhmj.ResolveCommand 或 dhmj.ResumeCommand
  → 按 service_name Call dhmjattack.TableJoinGameCommand → 本人快照

终局 → Send DhmjRoundEndPushCommand → 向在线同桌玩家推送裁决
tableTickCommand → 保存原请求 → Call settlementwrite.SettleTransferGroupWithFeesCommand
  → 确认回执并尝试清理 Redis
  → Send DhmjSettlementPushCommand → 在线玩家收到本人回执
```

Tick 内可以先裁出终局、发出终局事件，再尝试结算。原桌回看和节点重启的边界见[麻将设计](DESIGN.md#10-定海麻将随机房与局末结算)。

### 4.5 同房滚服

```text
预检目标 NodeID → Call room.CheckRoomTargetCommand 和 room.GetRoomStatusCommand
  → Call online.SwitchReadyRoomNodeCommand，提交目标实例和当前修订号
  → 后续 ClaimRoomGameCommand 的新占用指向新节点，原占用仍指向原实例

旧实例完成牌桌、占用和账务清理 → Call online.ConfirmRoomDrainCommand → 退出
  → 控制台通过 GetRoomRolloutCommand 查询排空确认
```

[控制台操作](../nodes/online/README.md#滚服控制台) · [切换与恢复规则](DESIGN.md#41-同房间滚服)
