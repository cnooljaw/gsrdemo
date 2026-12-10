# 业务协议与节点调用

本文分为客户端 C/S 协议和节点间 RPC 两类，最后附主要调用链。只列当前接线；节点职责、存储与恢复设计见 [DESIGN.md](DESIGN.md)，运行和生成命令见 [README.md](../README.md)。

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
| 切换游戏 | 只有原游戏占用已释放才能进入另一款游戏。Leave 确认的是本连接离桌，牌局内离桌仍保留占用。见[公共桌协议](#13-公共桌协议) |
| 64 位整数 | 银子、UserID、SpawnSeq、Turn、版本和修订号在 TS 中使用 bigint，不先转 Number 再计算 |
| 消息交错 | 推送与其他请求响应可能交错；按当前路由、事件序号和余额修订号处理，不用到达顺序推断业务先后 |
| 超时 | 超时不表示未执行；客户端不自动重发命中或出牌，不换操作 ID 掩盖未知结果 |

客户端按下表指定预期的响应编号。只需确认成功的操作共用空消息 `1005 ActionAck`，请求失败时使用[通用错误](#17-错误)。

### 1.2 认证与登录

| 接口 | 请求 ID → 响应 ID | 请求字段 | 成功响应与边界 |
| --- | --- | --- | --- |
| PasswordAuth | 1003 → 1004 | `username string`、`password string` | `user_id uint64`、`access_token string`、`expires_at_ms int64`；只完成认证，不建立登录 |
| Login | 1001 → 1002 | `access_token string` | `user_id uint64`，可附 `resume_game string` 原游戏提示。验证 Token、绑定 Online 后成功，同连接只成功登录一次。提示为空不代表获准进入其他游戏 |

用户名为 1～64 字节，仅允许 `A-Z`、`a-z`、`0-9`、`_-.`，密码为 1～128 字节。Token 是 43 字符的 Base64URL 字符串；有有效 Token 时可直接 Login，无需再次提交密码。

未响应的认证或 Login 失败时，错误策略先封闭后续客户端业务，Dispatcher 经 Gate SendAndClose 尝试写出唯一 ErrorResponse 后有界关闭；接纳不保证送达。未登录新连接在密码认证或 Token 校验阶段失败，不会修改其他连接的在线绑定；Bind 后的失败边界见[失败、替换与断线](DESIGN.md#33-失败替换与断线)。普通断线不撤销 Token，Token 过期也不自动中断已登录连接。

### 1.3 公共桌协议

[Access Agent](../nodes/access/agent_table.go) 统一接收桌生命周期请求。`game` 可选 `mole`、`landlord` 和 `dhmj`。入桌按 `game` 找组件，后续请求按连接已进入的桌路由分发。

| 操作 | 请求 ID → 响应 ID | 请求字段 | 成功响应 |
| --- | --- | --- | --- |
| `EnterTable` | 1301 → 1302 | `game string, resume_only bool, room_id string` | `EnterTableResponse.result`，三种结果见下表 |
| `ReadyTable` | 1311 → 1005 | 空 | `ActionAck`，斗地主或麻将确认准备，准备和开局状态由事件通知。地鼠入桌即玩 |
| `GetTableSnapshot` | 1321 → 1322 | 空 | `GetTableSnapshotResponse.snapshot`，恢复当前可见场景 |
| `LeaveTable` | 1331 → 1005 | 空 | `ActionAck`，清除本连接的当前桌路由 |

| 入桌方式 | 请求参数与查找范围 |
| --- | --- |
| 普通入桌 | 传 `game`，`resume_only=false`，用 `room_id` 选房，省略时使用默认房。Online 优先返回有效的原占用。同一游戏沿用原房间和节点，另一游戏返回下表中的 `resume_game`。无有效占用时才申请新占用。 |
| 恢复原座 | 登录或入桌回包带 `resume_game` 时，以该值为 `game`，传 `resume_only=true`，省略 `room_id`。只恢复已有占用的原座。原占用已经失效或释放时，返回 `original_table_gone`。 |

| 入桌结果 | 客户端处理 |
| --- | --- |
| `snapshot TableSnapshot` | 已入桌，应用快照。用 `snapshot.room_id` 显示实际房号，包括跨房请求恢复到了原房的情况 |
| `resume_game string` | 账号仍占用该游戏，对该游戏发起 `resume_only=true` 的请求 |
| `original_table_gone` | 原座已消失且原占用已释放，或已经查不到有效原占用。Access 清除本连接的旧桌路由，客户端可以在当前连接另发普通 `EnterTable` 重新选房 |

恢复时游戏节点报告占用变更，Access 向 Online 核对当前占用。超时和通信故障走[通用错误](#17-错误)，结果未知时按[关闭边界](DESIGN.md#33-失败替换与断线)处理。Access 要求 Online 回包中的实际房号为非空字符串，异常时返回错误并关闭当前连接。

地鼠离桌成功表示成员已移除。该账号有待入账的命中时，离桌可以先回 `ActionAck`，占用在结清后释放。没有待入账命中时，确认原占用已释放后才回执。斗地主和麻将的局中离桌撤销当前连接的操作权，座位保留并由服务器托管。Leave 未确认时可按原路由重试。 [地鼠离桌契约](#24-mole进入与桌内操作)

`TableSnapshot` 包含 `table_id`、本人 `seat`、`phase`、在座 `players` 和事件 `revision`。每个玩家包含 `user_id`、`seat` 和 `ready`。玩法场景通过 `oneof state` 返回。地鼠使用 `mole MoleSnapshot`，斗地主使用 `landlord LandlordSnapshot`，麻将使用 `dhmj DhmjSnapshot`。

### 1.4 地鼠协议

[comMole](../nodes/access/commole.go) 使用[公共桌协议](#13-公共桌协议)进入、离开和恢复快照。离桌确认后接入清理桌路由，已接纳的账务继续处理。

| 接口 | 请求 ID → 响应 ID | 请求字段 | 业务响应 |
| --- | --- | --- | --- |
| Hit | 1021 → 1022 | `action_id string`、`spawn_seq uint64`、`hole int64`（0～8） | 接纳或重放时返回 `hit Hit` 和可选 `silver Balance`。目标失效时只带 `rejection="target_unavailable"` |

| 推送 | 消息 ID | 主要字段与含义 |
| --- | --- | --- |
| SnapshotPush | 1061 | `snapshot TableSnapshot`，当前桌和本人玩法状态 |
| BalancePush | 1062 | `silver Balance`，用绝对余额校正显示值 |

只有 Domain 错误 `mole.target_unavailable` 转为 HitResponse.rejection，表示本次未记账，可刷新快照后以新 ActionID 操作新目标；此时没有 hit/silver。其他错误使用 ErrorResponse。正常命中 `hit.status=accepted`；已明确拒绝的原请求重提可返回 `hit.status=rejected` 且无 silver，不能据此显示奖励。accepted 是内存接纳，不是财务入账完成；客户端继续玩法，不逐锤查询结算状态。

| 数据 | 字段 | 客户端使用约定 |
| --- | --- | --- |
| MoleSnapshot | `server_ms int64`、`targets[]`、`hits[]`、可选的 `silver Balance` | hits 只含本人记录，silver 仅在入桌响应出现。公共快照固定为 playing，事件 revision 为 0，座位从 0 开始 |
| Target | `spawn_seq uint64`、`hole int64`、`deadline_ms int64`、`claimed bool` | 操作当前目标实例，不能只按洞位命中 |
| Hit | `hit_id/action_id/status string`、`debit/credit int64`、`spawn_seq uint64`、`hole int64` | 同一已接纳操作不重复加减；ActionID 在当前登录内不复用 |
| Balance | `balance int64`、`available int64`、`revision uint64`；可选 `confirmed ConfirmedSilver` | balance 和 available 非负，revision 从 1 开始；balance 是显示余额，available 不含待确认奖励，按新 revision 采纳绝对值 |
| ConfirmedSilver | `amount int64`、`version uint64` | 确认金额和数据库版本一起出现；省略不等于零，不能覆盖已知确认值 |

`EnterTable` 通过 `snapshot.mole.silver` 返回当前余额基线。即时 Hit 的 silver 可不含 confirmed。access 校验内部回包的 balance、available、revision 及成对的确认余额/版本，缺失或类型错误不会作为默认零值下发。回执改变显示余额时才推送校正，不重复奖励、不复活目标。revision 仅在当前节点缓存生命周期内有效，重进用新基线重建；算法与恢复边界见[地鼠设计](DESIGN.md#5-地鼠即时玩法与后台入账)。

### 1.5 斗地主协议

入桌、准备、离桌和快照使用[公共桌协议](#13-公共桌协议)。[comLandlord](../nodes/access/comlandlord.go) 按目录返回的 ServiceName 直呼牌桌。

| 接口 | 请求 ID → 响应 ID | 请求字段 | 当前成功响应 |
| --- | --- | --- | --- |
| Call | 1171 → 1005 | `turn uint64`、`yes bool` | `ActionAck`；叫/不叫结果广播全桌 |
| Rob | 1181 → 1005 | `turn uint64`、`yes bool` | `ActionAck`；抢/不抢结果广播全桌 |
| Play | 1121 → 1005 | `turn uint64`、`cards int64[]` | `ActionAck`；空 cards 表示不出，出牌事件广播全桌 |
| Trustee | 1201 → 1005 | `enabled bool` | `ActionAck`；本人开启或取消托管，状态由事件广播 |

事件均带 `table_id` 和牌桌内递增的 `revision`，普通事件包括操作本人；具体字段以 [game.proto](../nodes/access/proto/demo/v1/game.proto) 为准。

| 推送 | 消息 ID | 主要字段与含义 |
| --- | --- | --- |
| Seat | 1191 | `user_id, seat, joined, ready`；坐下、准备取消或回收座位 |
| Ready | 1192 | `user_id, seat, ready`；玩家准备 |
| Deal | 1193 | `hand, turn, turn_seat, start_ms, deadline_ms, server_ms, redeals`；每人只收到自己的手牌，等待服务器开放叫地主 |
| Bid | 1194 | `user_id, rob, yes, phase, turn, turn_seat, start_ms, can_act, deadline_ms, server_ms, candidate_seat, landlord_seat, multiplier, bottom, redealt`；叫抢及确定地主 |
| Play | 1195 | `user_id, cards, remaining, phase, turn, turn_seat, start_ms, can_act, deadline_ms, server_ms, last_cards, last_seat, winner_seat, multiplier`；空 cards 为不出 |
| Settlement | 1196 | `settlement`；每人只收到自己的实际扣返和确认余额 |
| Trustee | 1197 | `user_id, trustee, start_ms, deadline_ms, server_ms`；托管状态和当前时间信息 |
| Turn | 1198 | `phase, turn, turn_seat, deadline_ms, server_ms`；动画等待结束，服务器开放当前轮次 |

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

进行中 `LeaveTable` 只断开推送并保留牌位，超时动作继续。出牌事件先通知动作；局末结算确认后单独发送 Settlement，主动 `GetTableSnapshot` 仍可能读到 pending，其默认零余额不代表已确认余额。成功响应表示牌桌已执行动作，不表示广播一定送达；失败、断线或超时可能结果未知，不盲目重复出牌。

客户端以 `EnterTable` 或 `GetTableSnapshot` 返回的 revision 建立基线，对同桌事件按序应用，忽略已包含的旧事件，发现缺口请求快照；同一事件序号对每名在线玩家均有对应消息，发牌和结算的内容按本人生成。缓冲过多事件、场景不一致或等待预计更新超时也可恢复场景；最后一条事件丢失不能单靠序号发现。TS 演示客户端按事件驱动，恢复时最多保留 128 条在途事件。计时由牌桌服务器判定：发牌后等待 3 秒、首次或重新领出前等待 0.5 秒，客户端须等 Turn 推送或快照显示 `can_act=true` 才提交操作；托管玩家仍不能手动操作。客户端以服务器时间点与 `server_ms` 的差值及本地单调经过时间估计恢复等待，不依赖本机日历时间。`turn` 仍只用于操作校验，不充当事件序号。

### 1.6 定海麻将协议

入桌、准备、离桌和快照使用[公共桌协议](#13-公共桌协议)。以下列出麻将专属动作和推送。

| 操作 | 请求 → 成功响应 | 请求字段 | 成功结果 |
| --- | --- | --- | --- |
| Discard | 1341 → 1005 | `turn uint64, tile int64` | `ActionAck`，本次出牌已执行 |
| Respond | 1351 → 1005 | `window_id uint64, action int64` | `ActionAck`，本人的选择已记录，窗口可能仍在等其他座位 |
| SelfWin | 1361 → 1005 | `turn uint64` | `ActionAck`，牌桌确认自摸 |
| Kong | 1371 → 1005 | `turn uint64, tile int64` | `ActionAck`，牌桌接受暗杠或补杠；补杠可能进入抢杠窗口 |
| PassSelf | 1381 → 1005 | `turn uint64` | `ActionAck`，放弃当前自选动作，进入出牌轮次 |
| Trustee | 1391 → 1005 | `enabled bool` | `ActionAck`，已达到请求的托管状态，状态变化见 1402 |

`TableSnapshot.dhmj` 提供[麻将牌桌快照](#210-dhmj定海麻将凑桌与准备)的字段，`discards` 按座位组织，每座的牌放在 `tiles` 中。`hand` 只含本人暗手，`settlement` 也只带本人的资金结果。重登时通过 `EnterTable` 恢复原座并取得当前场景，事件缺号时调用 `GetTableSnapshot`。

等待区变化使用 `1401 DhmjSeatPush`，字段为 `table_id string, revision/user_id uint64, seat int64, joined/ready bool`，`request_id` 为 0。`seat` 是发生变化的座位，`joined=false` 表示离座且 `ready=false`。进桌者收到含本人座位的快照，其他在线玩家收到座位事件。首次准备的事件也发给本人，离桌事件发给仍在桌上的在线玩家。恢复原座或重复准备时沿用当前座位状态。

Access 取当前连接的 UserID 和 LoginID，牌桌按服务器轮次、响应窗口和可选动作裁决。Respond 的动作编号见[麻将牌桌 RPC](#210-dhmj定海麻将凑桌与准备)。`ActionAck` 只确认当前请求，不附牌面或结算数据。收到 Respond 的成功回执后，客户端可清空原 `window_id` 的本人选项，窗口和截止时间由后续推送更新。若已进入新窗口，保留新窗口选项。请求超时后，可用 `GetTableSnapshot` 确认当前状态。

Access 支持推送 `1396 DhmjSettlementPush`，字段为 `table_id` 和本人 `settlement`，`request_id` 为 0。结算确认后，牌桌向在线玩家发送本人回执。此推送独立于玩法事件的 `revision`。漏收时，可在原牌桌和本人座位仍保留期间读取快照。终局后快照先带 `round_end`，生成结算请求后带本人 `settlement`，其状态在确认入账前为 `pending`。座位回收与节点重启的边界见[麻将设计](DESIGN.md#10-定海麻将随机房与局末结算)。

`1392 DhmjDiscardPush` 发给同桌在线玩家，`request_id` 为 0。字段为 `table_id string, revision/turn uint64, seat/tile int64`，`turn` 是本次出牌使用的轮次。等待区和开局后的牌局事件共用一条递增序号，第一位玩家进桌从 1 开始。快照始终返回当前 `revision`，客户端可忽略快照已包含的事件，发现缺口时可重新请求快照。

摸牌和补花推送发给同桌在线玩家。两条消息都带 `table_id string, revision uint64, seat/remaining int64`，`remaining` 是当前牌墙余量，`request_id` 为 0。

| 推送 | 公开字段 | 本人字段 |
| --- | --- | --- |
| 1393 `DhmjDrawPush` | `turn uint64`，此次摸牌开启的轮次 | `tile int64`，补花后最终摸到的普通牌 |
| 1394 `DhmjFlowerPush` | `flowers int64[]`、`from_draw bool`、`hand_count int64`，按顺序列出花牌，标记是否来自本次摸牌，并给出该座位应用本事件后的暗手张数 | `replacements int64[]`，逐项对应花牌，0 表示终局未补牌 |

来自摸牌的补花链用 Flower 展示，用 Draw 将最终普通牌加入暗手并增加一张。Flower 的张数已包含起手花未补回的扣减，后续 Draw 的牌另计。起手花替换按 Flower 更新本人暗手。

四人准备后发送 `1395 DhmjDealPush`，字段为 `table_id string, revision uint64, seat/dealer_seat/remaining int64, player_ids uint64[], hand int64[]`，`request_id` 为 0。`player_ids` 按 0～3 号座位排列，`seat` 表示接收者，`hand` 为本人 13 张起手牌。发牌是牌桌首条事件，先于补花和首摸。

`1397 DhmjTurnPush` 在操作阶段、活动座位、窗口、截止时间或活动座位的操作权变化时发给同桌在线玩家，`request_id` 为 0。牌桌在一次推进的其他事件发出后发送最终生效的阶段。快照的 `operation_phase` 与此处的 `phase` 对应。

| 字段 | 含义 |
| --- | --- |
| `table_id/phase string, revision/turn uint64, seat/active_seat int64` | 同桌事件序号，接收者座位和当前活动座位。阶段为 `discard`（出牌）、`self`（自选）、`respond`（响应）或 `finished`（终局） |
| `server_ms/deadline_ms int64` | 服务端当前时间与截止时间。终局截止时间为 0 |
| `window_id uint64, window_tile int64, rob_kong bool` | 响应窗口编号、牌值及是否抢杠。窗口外为 0 或 false |
| `offers/concealed_kongs/added_kongs int64[], can_self_win/can_discard bool` | 发给接收者本人的操作选项。响应用 `offers`，自摸和自杠候选仅在本人自选阶段提供 |

`1402 DhmjTrusteePush` 向同桌在线玩家广播变化的托管状态，字段为 `table_id string, revision uint64, seat int64, enabled bool`，`request_id` 为 0。`seat` 是状态变化的座位。手动开启、取消和超时自动开启均使用此事件，重复设置相同状态沿用原序号。若自动开启伴随自动出牌，先发托管变化，再发出牌。操作权和截止时间仍由轮次事件或快照提供。

同桌在线玩家收到以下裁决推送。两条消息都带 `table_id string, revision uint64`，`request_id` 为 0。

| 推送 | 业务字段 |
| --- | --- |
| 1398 `DhmjMeldPush` | `seat/meld_index int64, meld DhmjMeld`。`seat` 是副露所属座位，`meld_index` 从 0 开始，补杠更新原碰的位置 |
| 1399 `DhmjRoundEndPush` | `round_end DhmjRoundEnd`。含 `kind string, optional source_seat/tile int64, rob_kong bool, winners list`，每个赢家为 `seat/point int64` |

`round_end.kind` 为 `draw`、`discard_hu`、`self_hu`、`kong_flower` 或 `eight_flowers`。点炮、抢杠和直杠开花带 `source_seat`。流局和八花省略胡牌张 `tile`。一炮多响的赢家放在同一条终局消息里，已确认的资金结果通过 1396 发给本人。`DhmjSnapshot` 也提供可选的 `round_end` 字段。

### 1.7 错误

| 项目 | 当前约定 |
| --- | --- |
| 通用错误 | S2C 9001 `ErrorResponse{code, message}`，关联原 request_id；不是正常业务响应 |
| 客户端错误类别 | 1=INVALID_REQUEST、2=UNSUPPORTED_MESSAGE、3=INTERNAL；使用框架安全文案，不直接暴露内部 Domain Code 或 SQL 诊断 |
| 错误的执行含义 | 收到错误或连接中断不能一概解释为操作未执行；明确的 target_unavailable 业务拒绝另见地鼠表 |

## 2. 节点间 RPC 调用

### 2.1 地址、参数与完成语义

表中位置参数按实际 Handler 顺序列出。`U=UserID uint64`、`L=LoginID string`、`N=AccessNode string`、`A=AgentName string`、`M=Membership string`，均由服务端填写；`map` 表示 `map[string]any`，`list` 表示 `[]any`。

| 项目 | 约定 |
| --- | --- |
| 定位 | `Node + ServiceName + CommandID`；节点来自 [nodes.yaml](../configs/nodes.yaml)，斗地主和定海麻将的牌桌 ServiceName 由各自目录返回，桌 ID 用于业务校验 |
| 命令归属 | CommandID 从属于 Service，不同 Service 可重复；公开命令由各自 Service 文件生成到 `common/rpc/<service>`，维护约定见 [Go 代码规范](GO-CODE-STYLE.md#331-service-命令与共享契约)，当前入口见 [Service 契约与寻址](DESIGN.md#23-service-契约与寻址) |
| 生成边界 | 名称和编号同步的检查不能代替参数、结果和完整接线验证；Service 公私标记不提供网络隔离，具体规则见 [共享契约边界](GO-CODE-STYLE.md#331-service-命令与共享契约) |
| 编码 | 直接使用 GSR Cluster ValueCodec；整数为规范 int64/uint64，集合为 map/list，不额外包装内部 Protobuf |
| 调用者 | 受信任内部节点/管理工具；Cluster Source 不充当用户身份 |
| Call | 有限等待，返回结果或错误；超时后远端可能已执行，不能盲目新建身份重试 |
| Send | nil 只表示本地接纳，不代表远端执行或客户端收到；结算通过 Call 获取完成结果 |
| 等待预算 | access 的后端 Call 最多 3s；mole/landlord 的游戏协调和结算等待分别见[地鼠故障边界](DESIGN.md#54-检查点与故障边界)、[斗地主恢复](DESIGN.md#63-重试清理与恢复)；Auth SQL 2s、Token I/O/本地 Call 500ms；结算 SQL 2s |
| 标识 | U 非零；Online/游戏/结算的字符串标识通常为 1～128 字节可见 ASCII，不裁剪、不改大小写；各入口额外限制另列 |

### 2.2 login：认证与凭据

Node 为 `login`，入口见 [AuthService](../nodes/login/authservice.go)、[TokenService](../nodes/login/tokenservice.go)，共享命令分别见 [Auth 契约](../common/rpc/auth/commands.gen.go)、[Token 契约](../common/rpc/token/commands.gen.go)。

| Service | Command 常量 | CommandID | 调用方与方式 | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- | --- |
| `auth` | `AuthenticateCommand` | 1 | Agent，Cluster Call | `username string, password string` | map 含 `user_id uint64`、`access_token string`、`expires_at_ms int64` |
| `token` | `IssueCommand` | 1 | 受信任的签发入口，Auth 本地 Call 使用 `issueCommand` | `userID uint64` | 同上，每次签发新凭据 |
| `token` | `VerifyCommand` | 2 | Agent，Cluster Call | `access_token string` | `user_id uint64` |
| `token` | `RevokeCommand` | 3 | 受信任的管理调用，Call | `access_token string` | 删除时返回 true，缺失时返回 false |

Verify 不续期，Revoke 不踢已登录连接。账号不存在和密码错误统一拒绝；接口不负责创建账号或钱包。Token 的 Redis 格式、TTL 和重启边界归[认证设计](DESIGN.md#32-密码认证与-token-登录)，不在协议文档重复展开。

### 2.3 online：登录位置与游戏占用

Node/Service 均为 `online`，见 [OnlineService](../nodes/online/onlineservice.go)，共享命令见 [生成契约](../common/rpc/online/commands.gen.go)。

| Command 常量 | CommandID | 调用方与方式 | 顺序参数 | 成功结果与边界 |
| --- | ---: | --- | --- | --- |
| `BindCommand` | 1 | Agent，Call | `U, L, N, A` | 被替换的位置 map，首次绑定或当前同地址重复提交返回 nil |
| `LookupCommand` | 2 | 游戏进入协调，Call | `U` | 当前位置 map，无记录时返回 nil |
| `UnbindCommand` | 3 | Agent 通常用 Call，清理未确认登录时用 Send | `U, L` | 仅在 LoginID 匹配时删除当前位置并返回 true |
| `GetGameCommand` | 4 | Agent 获取登录提示或恢复原桌，游戏节点校验占用。均用 Call | `U, L` | 按当前登录读取账号占用，无占用返回 nil |
| `ReleaseGameCommand` | 6 | 游戏确认回收后调用。Agent 在本次占用申请结果未知或首次入桌被明确拒绝时也可调用 | `U, game string, gameNode string, claimID string` | 只删除完整匹配的占用并返回 true，无记录或不匹配返回 false。无需连接仍在线 |
| `StartGameNodeCommand` | 7 | 游戏节点启动方，Call | `gameNode, roomID, instanceID, stoppedInstanceID string` | 返回 `int64` 剩余租约毫秒，`0` 表示未取得。首次取得时绑定房号。旧实例 ID 为空时等待现有租约到期。确认旧进程已退出时传其实例 ID，匹配后立即换代。重复提交仍有效的同一实例只返回剩余时间 |
| `RenewGameNodeCommand` | 8 | 当前游戏实例，Call | `gameNode, instanceID string` | 有效实例续期后返回 `int64` 租期毫秒，`0` 表示该实例已无法续约 |
| `GetRoomNodeCommand` | 9 | 游戏节点、可信运维调用方，Call | `game, roomID string` | 当前接客节点 `game_node string` 和 `revision uint64`。有待确认的旧实例时另含 `previous_node/previous_instance_id string`。房间未配置返回 nil |
| `ClaimRoomGameCommand` | 11 | 房间入桌调用方，Call | `U, L, game, roomID, claimID string` | 优先返回仍有效的原占用。空 `roomID` 使用默认房间。新占用要求接客节点属于该房间且租约有效，否则返回 `online.room_unavailable` |
| `SwitchReadyRoomNodeCommand` | 12 | 可信运维调用方，Call | `game, roomID, gameNode, instanceID string, expectedRevision uint64, operator string` | 核对目标节点所属房号、房间修订号和预检实例，原子写入新分配和最近一次切换记录。返回 `revision uint64` |
| `GetRoomRolloutCommand` | 13 | 可信运维调用方，Call | `game, roomID string` | 最近一次切换记录。含 `game_node/instance_id/previous_node/previous_instance_id/operator string`、`revision uint64`、`switched_at_ms int64`。排空已确认时另含 `drained_at_ms int64`。有旧节点且尚未确认时返回 `previous_lease_active bool`，表示原实例的租约是否仍有效。没有记录返回 nil |
| `ConfirmRoomDrainCommand` | 14 | 排空中的原游戏节点，Call | `game, roomID, previousNode, previousInstanceID string, revision uint64` | 核对本次切换、原节点和原实例的租约，保存首次确认的 Unix 毫秒并返回。已记录的同实例重试返回原时间 |

房号全局唯一。首次开房传修订号 0，同时绑定房号的游戏归属。读取房间分配或切换记录、切换节点及确认排空时，游戏归属不匹配返回 `online.room_game_mismatch`。启动登记或切换时，节点归属另一房间返回 `online.game_node_room_mismatch`。新占用申请遇到归属不匹配，返回 `online.room_unavailable`。

运维先确认目标的游戏、房间及接客就绪状态，再携其实例 ID 切换。旧修订号返回 `online.room_route_changed`，目标无有效租约返回 `online.game_node_unavailable`，目标换代返回 `online.room_target_changed`。修订号及目标校验通过后，重复指定当前接客节点会返回当前修订号，保留原切换记录。切换结果未知时，先读取当前分配和最近一次记录。记录里的实例 ID 表示切换当时的实例。

按[同房滚服规则](DESIGN.md#41-同房间滚服)暂缓下一次切换时，`SwitchReadyRoomNodeCommand` 返回 `online.room_drain_pending`，控制台 HTTP 返回 409。

排空确认的节点或实例身份不匹配时返回 `online.room_drain_source_changed`。旧租约失效后，只能读取已保存的确认时间。

位置 map 含 `login_id/access_node/agent_name string`。不同 LoginID 按目录实际处理顺序替换。当前 LoginID 提交不同地址时，返回冲突并保留原绑定。Online 只保存当前绑定，Access 为每次登录生成新 LoginID。

Bind 超时可能已经生效，access 不自动重发，只尝试清理候选 LoginID 并关闭连接；Lookup 只给当时快照，不证明远端从未执行。位置命中不保证连接仍然存活；旧连接清理不会删除新绑定，Online 重启后需要显式登录重建。

房间占用 map 含 `game/game_node/claim_id/instance_id/room_id string`。滚服改变后续房间分配，现有占用保留申请时的 `game_node` 和 `instance_id`。Access 的普通入桌统一调用 `ClaimRoomGameCommand`。

#### 游戏节点房间运维

Online 控制台按配置的目标 NodeID Call `room`，各节点的房间服务直接处理 [公共房间命令](../common/gamenode/room.go)。控制台切换前核对状态里的游戏、房间、节点和预检实例，再调用 Online 的 `SwitchReadyRoomNodeCommand`。斗地主 CLI 也通过 `room` 预检目标和查询状态。

| Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | ---: | --- | --- |
| `CheckRoomTargetCommand` | 12 | `roomID string` | 房间相符且目标可接客时返回 `instanceID string` |
| `GetRoomStatusCommand` | 13 | `roomID string` | `game/room_id/game_node/instance_id/mode string`、`lease_deadline_ms int64`、`waiting_tables/playing_tables/settling_tables/cleaning_tables uint64`。地鼠另带 `pending_hits/held_claims uint64` |

读取或申请时会回收已失效实例的旧占用。`online.stale_login` 表示登录已失效。Access 为每次新占用生成 ID。申请结果未知或回包异常时，Access 尚未转发入桌，先按本次 ID 核对候选占用及其实际节点，再尝试条件释放并返回原错误。

若清理未确认且占用仍在，改选游戏会收到 `resume_game`。客户端对原游戏发起恢复请求，游戏节点确认无原座并释放占用后，Access 返回 `original_table_gone`，玩家可以重新选择。游戏节点须先停止接纳原占用 ID 的入桌与恢复，再释放记录。Redis 与生命周期边界见 [Online 设计](DESIGN.md#4-online-位置目录)。

### 2.4 mole：进入与桌内操作

Access 按 Online 占用返回的实际 NodeID 调用 [房间服务](../nodes/mole/roomservice.go) 和 [MoleService](../nodes/mole/moleservice.go)。共享常量见 [房间服务契约](../common/rpc/moleentry/commands.gen.go)与 [Mole 契约](../common/rpc/mole/commands.gen.go)。表中的 `tableID string` 对应快照字段 `table_id`，随业务参数传给 MoleService。

| Service | Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- |
| `mole-entry` | `MoleEnterGameCommand` | 2 | `U, L, N, A, claimID string, resumeOnly bool` | 核对当前登录和 Access 已申请的账号占用，返回地鼠快照和 `silver`。`true` 只接管仍在桌的原成员，不选新桌 |
| `mole-entry` | `MoleLeaveGameCommand` | 3 | `U, L, claimID string` | true 表示已离桌。有本人命中待入账时保留原占用，待结清后由后台条件释放。无待入账时，确认原占用已释放或已不存在才返回 true |
| `mole` | `MoleHitCommand` | 2 | `U, L, tableID string, actionID string, spawnSeq uint64, hole int64` | Hit 字段 map。accepted 附 `balance/available int64, revision uint64`，已拒绝原记录可无余额 |
| `mole` | `MoleSnapshotCommand` | 3 | `U, L, tableID string` | 快照 map，`players` 为桌成员。Access 转成公共快照和地鼠场景 |

Access 核对 Snapshot 的 `table_id` 与当前桌一致，确认 Leave 后清理桌标识。断线时仍按 UserID、LoginID、占用 ID 尽力调用 `MoleLeaveGameCommand`，不要求已有桌 ID。非法回包处理见[失败与断线](DESIGN.md#33-失败替换与断线)。

房间服务核对原占用、实际节点、当前进程 `instance_id` 及配置的房间。占用不匹配返回 `mole.game_claim_mismatch`，本地租约失效返回 `mole.lease_expired`。原座已离开但本人结算或占用释放待确认时，恢复返回 `mole.settlement_pending`。`mole.original_table_gone` 表示确认没有原成员且原占用已释放或已不存在。排空时新入桌和新命中可返回 `mole.room_unavailable`。

`room` 和 `mole-entry` 指向同一个房间服务。预检和状态查询见[游戏节点房间运维](#游戏节点房间运维)。

内部余额视图字段为 `balance/confirmed_balance/available int64`、`version/revision uint64`；access 在 C/S 边界把 confirmed_balance/version 转成 ConfirmedSilver。只有 MoleService 明确返回 `mole.balance_required`，房间服务才调用 `settlementread.GetBalanceCommand`；已有内存账不接受查询结果覆盖。

同 LoginID/ActionID 的相同目标请求在记录保留期间返回原结果，冲突拒绝；服务端生成 HitID 并固定抽样，OperationID 沿用 HitID。客户端结果未知不换 ID 重抽，不经房间服务查询原 HitID。桌、成员和内存账的同步规则及恢复边界见[地鼠设计](DESIGN.md#5-地鼠即时玩法与后台入账)。

### 2.5 landlord：凑桌与牌桌操作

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

旧节点进入排空后，新的 Resolve 或开局返回 `landlord.room_unavailable`。本地租约失效返回 `landlord.lease_expired`。`room` 和 `landlord` 指向同一个房间服务。预检和状态查询见[游戏节点房间运维](#游戏节点房间运维)，具体行为见[斗地主牌桌排空](DESIGN.md#64-斗地主牌桌排空)。

Access 核对 Join、Snapshot 回包的 `table_id`，将快照 map 转成公共 `TableSnapshot` 及对应的斗地主字段。Ready、Call、Rob、Play、Trustee、Leave 的 `true` 转为 `ActionAck`。异常回包走[非法回包流程](DESIGN.md#33-失败替换与断线)。Join 超时可能已加入；仅在明确目标已消失时走 Discard，随后首次入桌可重选，恢复请求仍只查原桌。目录和牌桌之间的本地消息见[节点内协作](#29-节点内协作)。

Join 失败仍可能伴随旧成员回收的更新推送；该推送不代表本次进入成功，Call 继续返回原错误。成功 Join 广播入座事件，回收通知规则见[设计](DESIGN.md#63-重试清理与恢复)。

走账号占用时，`landlord.game_claim_mismatch` 表示请求与当前占用不一致。仅恢复请求可返回 `landlord.original_table_gone`：目录已无原桌，或原桌确认只有预留、没有实际座位，且原占用已释放或已不存在。该结果不会触发自动选桌；调用方重新读取账号占用后另发进入请求。Call 超时或节点不可达不能当作原桌已消失。

### 2.6 通用银子结算接口

mole、landlord 通过 `settlement_node` 指定目标（默认 `settlement`），dhmj 固定调用 `settlement`。调用方给 `Call` 传生成包里的 `ServiceName`、Command 常量和顺序参数。`CommandID` 是对应 Service 内的命令编号。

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

地鼠每锤一个单人 Operation，items 保留 `hammer_cost` 与 `hammer_reward` 两类，即使奖励为零也保留；斗地主每局一个 EqualGroup，三人的 changes 分类为 `game_win_loss`。settlement 不解释概率、牌型或业务输赢规则，detail 仅作归档。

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

斗地主由本桌直接 Call 写池，校验原 OperationID、终态和三名参与者余额后推送各自的结算事件，再清理待记录。结果未知保留原请求，确认后不再调用结算；等待预算、重试及恢复边界见[斗地主恢复设计](DESIGN.md#63-重试清理与恢复)。

地鼠由 Submission 直接 Call 写池并校验 BatchID、逐项结果和全部参与者余额；结果未知按原批次退避重试。有效回执先完成 Redis 检查点，再通过节点内消息交付 MoleService。等待与失败边界见[地鼠检查点设计](DESIGN.md#54-检查点与故障边界)。

写、读分别共用一个池名，由 GSR 在对应池内选择成员并返回结果，不传回执地址。Call 超时后必须按原 ID 和内容重试；池化作用见[入口与执行边界](DESIGN.md#71-入口与执行边界)，Call 与 SQL 的计时关系见[调用与超时](DESIGN.md#72-调用与超时)。钱包只能由独立管理入口初始化，普通 RPC 不创建钱包或提交 wallet_init。

### 2.7 回调 access：快照、校正与旧登录替换

目标均为对应玩家的 `AccessNode / AgentName`，以 Cluster.Send 调用。业务命令同属动态 Agent Service，共享常量见 [Agent 契约](../common/rpc/accessagent/commands.gen.go)，不包含固定 ServiceName。Agent 先核对当前 LoginID，游戏组件另核对自身路由。

| 来源 | Command 常量 | CommandID | 顺序参数 | 接收行为 | C/S MsgID |
| --- | --- | ---: | --- | --- | --- |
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
| 新登录 Agent | `ReplacedCommand` | 101 | `oldLoginID string` | 旧 Agent 仅在 LoginID 匹配时清理游戏、条件解绑并退出 | 关闭旧连接，无专用业务响应 |

推送 Send 接纳不等于客户端送达，不以玩家确认收包作为结算幂等或 Redis 清理条件。结算 Call 的回执由游戏处理，再按各自协议返回或推送客户端结果。

### 2.8 内部错误

以下是服务端稳定 Domain Code 及相关 GSR 错误。框架返回给客户端的错误见[第 1.7 节](#17-错误)。参数类型或数量错误与未知命令沿用 GSR `runtime.invalid_command_arguments` 和 `runtime.unknown_command`。

| 节点/能力 | 错误码 | 调用方处置 |
| --- | --- | --- |
| access 准入 | `access.login_required / enter_required / already_logged_in` | 拒绝当前请求；认证或登录请求失败时关闭当前连接 |
| access 公共桌 | `access.table_game_unavailable` | 请求的游戏暂不支持该公共桌操作 |
| access 游戏进入 | 保留原 RPC 错误 | 进入超时、取消、链路故障或未分类 Handler 失败时封闭后续请求并由 Gate 有界写出后关闭；明确业务拒绝、邮箱满或目标消失不按未知结果处理。已知路由的清理及无路由边界见[失败、替换与断线](DESIGN.md#33-失败替换与断线) |
| access 回包转换 | `access.invalid_backend_reply` | 客户端请求先封闭后续业务，经 Gate 尝试写出唯一安全错误后关闭，并尽力清理已知游戏路由和 Online；生命周期见[失败、替换与断线](DESIGN.md#33-失败替换与断线) |
| 认证 | `login.invalid_request / invalid_credentials / store_unavailable` | 不建立登录；账号不存在与密码错误不区分 |
| Token | `auth.invalid_token / token_store_unavailable` | 不放行，后者不能降级绕过 Redis 校验 |
| Online | `online.invalid_request / login_id_conflict` | 不修改非法目录状态，不复用旧登录身份 |
| mole | `mole.invalid_request / stale_login / conflict / busy / target_unavailable / online_unavailable / accounting_unavailable / insufficient_silver / operation_unknown` | 区分明确拒绝与未知结果；target_unavailable 的 C/S 特例见[地鼠协议](#14-地鼠协议) |
| landlord | `landlord.invalid_request / stale_login / invalid_turn / invalid_cards / busy / insufficient_silver` | 不盲目重复出牌；当前轮次与状态用快照核实 |
| landlord 保存待结算请求 | `landlord.invalid_request / operation_conflict` | 分别表示保存内容无效、相同 ID 内容冲突；暂停本桌自动提交，保留原请求及已有记录；详见[斗地主恢复边界](DESIGN.md#63-重试清理与恢复) |
| mole 结算调用接线 | `runtime.unknown_command / runtime.invalid_command_arguments` | Submission 按确定性错误暂停，保留原请求；恢复边界见[地鼠故障边界](DESIGN.md#54-检查点与故障边界) |
| landlord 结算调用接线 | `runtime.unknown_command / runtime.invalid_command_arguments` | 暂停本桌自动提交，保留原请求；恢复边界见[斗地主恢复边界](DESIGN.md#63-重试清理与恢复) |
| settlement 临时故障 | `settlement.store_unavailable` | 保留原请求，按游戏 owner 的限频策略重试；框架 ErrMailboxFull 同样退避，不能当成财务 rejected |
| settlement 确定性故障 | `settlement.invalid_request / identity_conflict / wallet_not_found / balance_overflow / version_overflow` | 保留请求并暂停自动重试，核查身份、格式、钱包或数值范围；后两项为新 Group 接口的错误 |

表中同一行的省略项沿用第一个完整前缀，例如 `login.store_unavailable`。本地 Redis/通知失败的恢复与退避由各游戏管理，详见设计文档，不新增通用重试器。

### 2.9 节点内协作

节点内协作使用本地 Call 或 Send。地鼠的房间服务、MoleService 和 Submission 通过消息协作，桌与内存账之间直接调用普通函数。

| 调用方 → 目标 Service | 本地 Command 常量 | CommandID | 方式 | 顺序参数 | 结果与来源限制 |
| --- | --- | ---: | --- | --- | --- |
| `mole-entry` → `mole` | `moleJoinTableCommand` | 1 | Call | `U, L, N, A, seed map, claimID string, resumeOnly bool`。`claimID` 必填。`seed` 可为 nil，否则含 `amount int64, version uint64` | 完整快照及 silver。缺账户且无 `seed` 返回 `mole.balance_required`，不修改状态。仅非零本地来源 |
| `mole-entry` → `mole` | `moleLeaveGameLocalCommand` | 13 | Call | `U, L, claimID string`。`claimID` 必填 | 移除匹配成员或确认没有成员后返回 true。仅非零本地来源。随后由房间服务释放占用 |
| Pulse → `mole` | `moleTickCommand` | 5 | Send | 无 | 先归批，再推进一批到期刷新。仅非零本地来源 |
| MoleService → 自身 ServiceID | `moleRefreshCommand` | 12 | Send | 无 | 分批刷新剩余到期的桌，仅接受自身来源，最多一条续批在途。预算与失败边界见[刷新调度](DESIGN.md#54-检查点与故障边界) |
| Submission → `mole` | `moleInitAccountingCommand` | 6 | Send | `pool molePool, sequence uint64` | 初始化恢复统计。仅非零本地来源 |
| Submission → `mole` | `moleSettlementReceiptCommand` | 7 | Send | `receipt batchReceipt` 独立快照 | 应用回执与余额校正。仅非零本地来源 |
| Submission / Pulse → `mole` | `molePauseCommand` | 8 | Send | 无 | 暂停新记账。仅非零本地来源 |
| MoleService → `mole-submission` | `submissionBatchCommand` | 1 | Send | `batch moleBatch` 独立快照 | 接纳原批次，结算完成后另行交付回执 |
| Pulse → `mole-submission` | `submissionTickCommand` | 2 | Send | 无 | 恢复、结算重试及回执交付 |

内部验收入口包括 `mole` 的 `moleBalanceCommand`（9，`U` → 余额视图）、`molePoolCommand`（10，无参数 → 确认统计）、`moleOperationStatusCommand`（11，`U, hitID string` → 状态 map 或 nil），以及 `mole-submission` 的 `submissionStateCommand`（3）。它们未接入客户端 MsgID，也不形成网络访问隔离。

斗地主的 AttackService 和 MainService 通过本地消息访问目录。目录核对桌命令的本地来源和已登记的 ServiceID，并核对续约及排空检查来自 MainService。桌记录已回收时，迟到的本地释放仍可幂等确认，成员核对返回 false。

| 调用方 → 目标 Service | 本地 Command 常量 | CommandID | 方式 | 顺序参数 | 结果 |
| --- | --- | ---: | --- | --- | --- |
| AttackService → `landlord` | `checkRouteCommand` | 3 | Call | `U, L, tableID string, M` | 当前身份匹配且预留尚未过期或已解除期限时返回 true |
| AttackService → `landlord` | `sealCommand` | 4 | Send | `tableID string, sealed bool` | 封桌接纳，无业务回执 |
| AttackService → `landlord` | `releaseCommand` | 2 | Call | `U, L, tableID string, M, waiting bool` | 同桌有新预留时返回 false，保留原座位。true 表示可以移除旧成员 |
| AttackService → `landlord` | `reconcileReservationsCommand` | 6 | Call | `tableID string, members [3]table.Member, stage tableDrainStage`，空位 UserID=0 | 更新目录的牌桌状态，返回是否仍占位、租约截止时间及排空状态 |
| MainService → `landlord` | `updateNodeLeaseCommand` | 8 | Call | `deadline time.Time` | 更新续约后的本地截止时间 |
| AttackService → `landlord` | `readNodeLeaseCommand` | 9 | Call | 无 | 本地租约截止时间 |
| MainService → `landlord` | `refreshRoomRouteCommand` | 10 | Call | 无 | 所有牌桌已确认清理并退出时返回本次滚服的修订号 `uint64`，尚不能确认时返回 0 |
| AttackService → `landlord` | `checkRoundStartCommand` | 11 | Call | `tableID string` | 最后一次 Ready 时核对本节点仍可开新局 |
| Pulse → 本桌 ServiceID | `tableTickCommand` | 8 | Send | 无 | 推进超时、结算重试及清理。仅接收非零本地来源 |

`reconcileReservationsCommand` 传 Go 值类型身份快照。入座确认、到期回收、重登保护和空桌退出见[斗地主设计](DESIGN.md#61-凑桌规则与可见性)及[恢复边界](DESIGN.md#63-重试清理与恢复)。完整注册见[斗地主目录](../nodes/landlord/roomservice.go)和[AttackService](../nodes/landlord/attackservice.go)。

### 2.10 dhmj：定海麻将凑桌与准备

[comDhmj](../nodes/access/comdhmj.go) 从账号占用取得实际 NodeID，向该节点的 `dhmj` 房间服务获取桌号、服务名和入座凭据，再直呼本桌。入座时核对 Online 占用的节点、房间和进程实例。客户端通过桌号识别同桌场景。命令定义见[房间服务契约](../common/rpc/dhmj/commands.gen.go)和[牌桌契约](../common/rpc/dhmjattack/commands.gen.go)。

| Service | Command 常量 | CommandID | 顺序参数 | 成功结果 |
| --- | --- | ---: | --- | --- |
| `dhmj` | `ResolveCommand` | 1 | `U, L` | `table_id, service_name, membership`，均为字符串。有原桌则保留原桌地址，否则预留等待桌空位 |
| `dhmj` | `ResumeCommand` | 7 | `U, L, claimID string` | 只为原桌刷新 Membership，返回同 Resolve 的路由 map |
| `dhmj` | `DiscardCommand` | 2 | `tableID string` | 确认目标牌桌已消失后清理目录记录 |
| 本桌服务名 | `TableJoinGameCommand` | 12 | `U, L, N, A, M, claimID string, resumeOnly bool` | 核对 Online、入座凭据和占用，返回本人快照。`true` 只恢复原座；`false` 用于以新占用首次入桌 |
| 本桌服务名 | `TableReadyCommand` | 9 | `U, L` | true。钱包至少 3000，四人准备后开局 |
| 本桌服务名 | `TableSnapshotCommand` | 1 | `U, L` | 本人快照，字段见下方 |
| 本桌服务名 | `TableLeaveCommand` | 10 | `U, L` | true。等待中或结算已确认时释放在线座位。局中离开立即取消本次登录的操作权，保留原座并托管 |
| 本桌服务名 | `TableDiscardCommand` | 2 | `U, L, turn uint64, tile int64` | true。当前座位出牌 |
| 本桌服务名 | `TableRespondCommand` | 3 | `U, L, windowID uint64, action int64` | true。提交对当前窗口的选择，裁决可能仍在等待其他座位 |
| 本桌服务名 | `TableSelfWinCommand` | 4 | `U, L, turn uint64` | true。确认自摸 |
| 本桌服务名 | `TableKongCommand` | 5 | `U, L, turn uint64, tile int64` | true。暗杠或发起补杠，补杠可能开启抢杠窗口 |
| 本桌服务名 | `TablePassSelfCommand` | 6 | `U, L, turn uint64` | true。放弃当前自选动作，进入出牌轮次 |
| 本桌服务名 | `TableTrusteeCommand` | 7 | `U, L, enabled bool` | true。设置托管状态 |

Respond 动作编号为 1 右吃、2 中吃、3 左吃、4 直杠、5 碰、6 胡、7 过。两类轮次编号分别使用快照中的 `turn` 和 `window_id`。玩法动作由牌桌核对 UserID 和当前 LoginID 并定位座位。玩法请求在开局后才生效。

`dhmj.game_claim_mismatch` 表示原占用与当前请求的 ID、节点、房间或进程实例不符。本地租约到期返回 `dhmj.lease_expired`。节点未分配为接客目标时，新 Resolve 或开局返回 `dhmj.room_unavailable`。仅恢复时如原桌确认已不存在、没有实际座位或座位回看窗口已过期，且原占用已释放或已不存在，返回 `dhmj.original_table_gone`。该结果不会自动转入新桌；Call 超时或节点不可达也不能当作原桌消失。

`room` 和 `dhmj` 指向同一个目录 Service。预检和状态查询见[游戏节点房间运维](#游戏节点房间运维)。

牌桌通过本地 Call 核对预留、封桌和释放座位。目录按本地来源 ServiceID 核对牌桌。牌桌 Pulse 通过 `tableTickCommand` 唤醒本桌，推进截止时间、结算与回收。事件和个人资金回执由牌桌直接 Send 到各在线 Agent。重登期限见[麻将设计](DESIGN.md#10-定海麻将随机房与局末结算)。

| 调用方 → 目标 Service | 本地 Command 常量 | CommandID | 方式 | 顺序参数 | 结果 |
| --- | --- | ---: | --- | --- | --- |
| MainService → `dhmj` | `updateNodeLeaseCommand` | 8 | Call | `deadline time.Time` | 目录确认更新本地租约截止时间 |
| MainService → `dhmj` | `refreshRoomRouteCommand` | 10 | Call | 无 | 刷新房间分配。所有桌已确认清理并退出时返回排空修订号 `uint64`，尚未完成时返回 0 |
| AttackService → `dhmj` | `sealCommand` | 4 | Call | `tableID string` | 房间实例开局前核对接客分配，再封桌 |
| AttackService → `dhmj` | `reconcileReservationsCommand` | 6 | Call | `tableID string, members [4]table.Member, stage tableStage`，空位 UserID=0 | 核对成员、预留和牌桌阶段，返回目录是否仍占位、租约截止时间和排空标志 |

| 本人快照 | 字段 |
| --- | --- |
| 等待、进行中及结束 | `table_id string, seat int64, phase string, revision uint64, players list`。`players` 元素含 `user_id uint64, seat int64, ready bool` |
| 开局后公开状态 | `dealer_seat/remaining int64` 为庄家座位与牌墙余量，0 分别表示 0 号座位和牌墙耗尽。当前轮次用 `active_seat int64, turn/window_id uint64, window_tile/server_ms/deadline_ms int64`，无对应窗口或截止时为 0。`discards/hand_counts/trustees` 按座位返回弃牌、暗手数量和托管标志。`operation_phase string, rob_kong bool` 与轮次推送的阶段和抢杠标记一致 |
| 开局后公开副露与花牌 | `seat_tiles list` 按 0～3 号座位排列，每项含 `flowers list`、`melds list`。副露项含 `kind string, source_seat int64, tiles list`，种类为 `eat`、`pong`、`direct_kong`、`concealed_kong`、`added_kong`。暗杠牌值公开，来源为本人座位；补杠保留原碰的来源。牌值为 int64 |
| 开局后本人状态 | `hand` 为本人暗手。`offers` 为本人尚未提交的窗口可选动作编号，有选项时也可过。`self_action/can_self_win/can_discard bool` 表示本人能否自选、自摸或出牌。`concealed_kongs/added_kongs` 为暗杠、补杠候选牌值。牌值和动作编号均为 int64 |
| 终局裁决 | `round_end` map，与 1399 本体一致，包含结束原因和所有赢家 |
| 终局结算 | 可选 `settlement` map。已生成请求时返回 `operation_id/status string`。committed 时包含本人 `user_id uint64, fee/paid/received/balance int64, version uint64`。`paid` 与 `received` 只统计本局实际付款，手续费单列 |

## 3. 主要调用链

以下只串联前文已定义的入口；箭头中的 Call/Send 区分等待结果和提交通知，本地步骤单独标明。

### 3.1 认证、登录与旧连接替换

```text
C2S_PASSWORD_AUTH（1003）
  → Agent Call auth.AuthenticateCommand
  → Auth 校验 MySQL 中的账号凭据，本地 Call issueCommand 签发 Token
  ← S2C_PASSWORD_AUTH（1004），返回平台 Token（尚未登录）

C2S_LOGIN（1001）
  → Agent Call token.VerifyCommand，取得 UserID 并生成本次 LoginID
  → Agent Call online.BindCommand，绑定新连接，返回被替换的位置
  → 若有旧位置，向旧 AccessNode / AgentName Send accessagent.ReplacedCommand(oldLoginID)
  → Agent Call online.GetGameCommand 读取原游戏提示
  ← S2C_LOGIN（1002），返回 UserID 和可选的 resume_game

旧 Agent 收到 ReplacedCommand 且 LoginID 匹配
  → 尽力离开游戏 → Call online.UnbindCommand(UserID, oldLoginID)
  → Exit → OnStop 关闭旧连接
```

旧 Agent 的处理独立于登录回包。在线位置、旧连接关闭和座位接管的时机见[失败、替换与断线](DESIGN.md#33-失败替换与断线)。

### 3.2 地鼠进入与一次命中

```text
EnterTable(game="mole")
  → Agent 取得或核对 Online 占用，再 Call moleentry.MoleEnterGameCommand
  → 房间服务核对 Online 登录和占用
  → 房间服务本地 Call moleJoinTableCommand
  → 缺余额时 Call settlementread.GetBalanceCommand，带确认余额重试 moleJoinTableCommand
  ← EnterTableResponse，返回完成选桌、入座和账户初始化后的快照，余额在 snapshot.mole.silver

C2S_HIT（1021）
  → Agent Call mole.MoleHitCommand，传入TableID和本次命中参数
  → 桌内校验目标、固定 HitID 与扣返，普通函数调用内存账
  ← S2C_HIT（1022），首次接纳返回 HitID 和内存余额，客户端可继续
```

### 3.3 地鼠后台入账与差异校正

```text
MoleService 归批后，向 Submission 本地 Send submissionBatchCommand（原批次）
  → Submission 保存 Redis 原批次
  → Call settlementwrite.SettleBatchCommand（原 BatchID 和内容）
  → 池成员提交 MySQL，直接返回完整回执或错误
  → Submission 校验回执，完成 Redis 统计和检查点；失败保留原请求/已收到的回执
  → 本地 Send moleSettlementReceiptCommand（完整回执），MoleService 应用确认余额并释放待扣
  → 显示余额有差异时 Send accessagent.MoleBalanceCorrectionPushCommand 给当前 Agent
  → Agent 下发 S2C_BALANCE_PUSH（1062）
```

### 3.4 斗地主一局与三人结算

```text
EnterTable(game="landlord") → Agent 取得或核对 Online 占用
  → 首次 Call landlord.ResolveCommand，恢复 Call landlord.ResumeCommand
  → 用返回的 service_name Call landlordattack.TableJoinGameCommand
  → 牌桌核对 Online 和本地成员实例 → EnterTableResponse 返回本人快照
ReadyTable → Call landlordattack.TableReadyCommand
  → 牌桌 Call settlementread.GetBalanceCommand 做准入，广播准备，全员就绪时发牌
  ← S2C_ACTION_ACK（1005）

C2S_LANDLORD_CALL（1171）→ Call landlordattack.TableBidCommand
C2S_LANDLORD_ROB（1181）→ Call landlordattack.TableRobCommand
C2S_LANDLORD_PLAY（1121）→ Call landlordattack.TablePlayCommand
  → 牌桌核对当前 Turn，更新状态并向三人 Send 对应事件
  → 最后一手固定 OperationID 与三人金额，并在本次回调尝试结算
  ← S2C_ACTION_ACK（1005），确认操作已执行

局末尝试结算（最后一手发起，待确认时由 Pulse 推进）
  → 保存 Redis 待请求后 Call settlementwrite.SettleEqualGroupCommand
    ├─ 有效回执 → applyReceipt → 向在线玩家的 Agent Send accessagent.LandlordSettlementPushCommand
    │  → Agent 下发 S2C_LANDLORD_SETTLEMENT_PUSH（1196）个人结算结果
    │  → 删除 Redis 待记录，删除失败只重试删除
    └─ 结果未知 → 保留同一 OperationID 和金额，按原请求重试
```

### 3.5 定海麻将牌桌操作与终局

```text
EnterTable(game="dhmj") → Agent 取得或核对 Online 占用
  → 首次 Call dhmj.ResolveCommand，恢复 Call dhmj.ResumeCommand
  → 按服务名 Call dhmjattack.TableJoinGameCommand，取得本人快照
ReadyTable → Call dhmjattack.TableReadyCommand，四人准备后发牌
出牌 → Call dhmjattack.TableDiscardCommand，校验登录和轮次，返回 ActionAck

终局裁决 → 牌桌 Send accessagent.DhmjRoundEndPushCommand
  → Agent 下发 S2C_DHMJ_ROUND_END_PUSH（1399）

tableTickCommand 发现已终局 → 牌桌计算理论付款
  → 保存原请求到 Redis → Call settlementwrite.SettleTransferGroupWithFeesCommand
  → 校验回执并尝试清理 Redis，清理失败时后续只重试删除
  → 牌桌向在线玩家 Send accessagent.DhmjSettlementPushCommand
  → Agent 下发 S2C_DHMJ_SETTLEMENT_PUSH（1396）个人回执
```

Tick 内的超时动作同样可以裁出终局，本次 Tick 发完终局事件后继续结算。 [牌桌时序](DESIGN.md#10-定海麻将随机房与局末结算)

三个游戏在结算结果未知时都使用原 ID 和原内容重试。客户端通过游戏响应或推送接收结果。节点重启只补交已经持久化的账务请求，具体可恢复的状态见[持久化与故障汇总](DESIGN.md#8-持久化与故障边界汇总)。
