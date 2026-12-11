# GSR Demo

基于 **GSR v1.0.5** 的多节点游戏示例，包含打地鼠、三人斗地主和四人定海麻将。TypeScript 命令行客户端演示登录、玩法事件和银子结算。

调用链：客户端 → access → login / online / mole、landlord 或 dhmj → settlement → MySQL。Redis 保存临时认证 Token、地鼠批次和统计检查点，以及斗地主和麻将的待结算请求。

首次接触项目可看 [GSR 游戏业务教程](docs/gsr-game-business.html)，从本地运行开始读三款游戏的调用和代码。节点设计和调用契约见 [DESIGN](docs/DESIGN.md) 与 [PROTOCOL](docs/PROTOCOL.md)。开发新游戏可用[接入清单](docs/gsr-game-business.html#/26)逐项勾选。同房切换见[滚服演示](docs/gsr-game-business.html#/29)。

## 运行 Demo

打开系统终端（macOS Terminal、iTerm 或编辑器集成终端均可），使用 **zsh**，先用 `cd` 进入 **gsrdemo 根目录**。下面标为 **Shell** 的命令都在该终端执行，包括 `go`、`node`、`npm` 命令；标为 **SQL** 的语句在登录 MySQL 后的 `mysql>` 控制台执行。

首次完成第 1～3 步，演示地鼠时再完成第 4 步。之后确认 MySQL、Redis 已运行，从第 5 步启动。

### 1. 准备环境

需要 Go 1.24+、Node.js 22.15+、npm、MySQL 8.0+ 和 Redis。先启动本机 MySQL，监听 `127.0.0.1:3306`。

在一个单独终端启动演示用 Redis；已有符合配置的 Redis 时跳过：

```shell
mkdir -p .cache/redis
LC_ALL=C redis-server --bind 127.0.0.1 --port 6379 \
  --dir "$PWD/.cache/redis" --appendonly yes --appendfsync always \
  --maxmemory-policy noeviction
```

保持该终端运行。另开终端安装客户端依赖并构建全部节点：

```shell
npm --prefix typeclient ci
./scripts/dev.sh build
```

构建产物为 `bin/<节点名>` 和 `typeclient/dist`；普通构建无需重新生成协议。

### 2. 初始化数据库与本机配置

建表脚本使用业务账号 `gsr_demo@127.0.0.1`。该账号不存在时，先执行 `mysql -u root -p` 登录 MySQL 创建，并自行设置密码：

```sql
CREATE USER IF NOT EXISTS 'gsr_demo'@'127.0.0.1' IDENTIFIED BY '替换为本机密码';
```

执行 `exit` 退出 MySQL，再在终端执行建库建表脚本，脚本同时授予业务账号所需权限：

```shell
mysql -u root -p < nodes/login/schema.sql
mysql -u root -p < nodes/settlement/schema.sql
cp -n configs/login-01.yaml configs/login-01.local.yaml
cp -n configs/settlement-01.yaml configs/settlement-01.local.yaml
cp -n configs/mole-01.yaml configs/mole-01.local.yaml
chmod 600 configs/login-01.local.yaml configs/settlement-01.local.yaml configs/mole-01.local.yaml
```

编辑这三份 `.local.yaml`（已有文件不会被复制命令覆盖）：

| 文件 | 需要填写或核对的字段 |
| --- | --- |
| `configs/login-01.local.yaml` | `mysql_dsn: "gsr_demo:本机密码@tcp(127.0.0.1:3306)/gsrdemo_login"` |
| `configs/settlement-01.local.yaml` | `mysql_dsn: "gsr_demo:本机密码@tcp(127.0.0.1:3306)/gsrdemo_settlement"` |
| `configs/mole-01.local.yaml` | `room_id: "3001"`；`redis_url` 默认 `redis://127.0.0.1:6379/0`；`redis_key` 默认 `gsrdemo:mole:accounting:v3` |

`.local.yaml` 不提交到 Git。节点地址统一在 [configs/nodes.yaml](configs/nodes.yaml)，相对文件路径以配置文件所在目录为基准。

[Online 配置](configs/online-01.yaml)的 `redis_url` 和 `redis_key` 用于游戏占用，默认复用本机 Redis，使用单独的键前缀。若使用 `configs/online-01.local.yaml`，同步模板的 `default_rooms` 和 `room_admin` 中对应的房间与候选节点。

### 3. 创建演示账号并初始化银子

**执行位置：终端中的 zsh，当前目录为 gsrdemo 根目录。** 完成前两步后，将下面整块命令保留换行粘贴到终端执行；看到密码提示后输入密码并按回车，输入内容不会显示。

这段 Shell 会依次调用已经构建的 `bin/login` 和 `bin/settlement`，创建 `demo1` 至 `demo4`，设置同一个演示密码，并使用返回的真实 UserID 初始化各自的钱包。

```shell
# Shell（zsh），在 gsrdemo 根目录的终端执行
read -rs 'demo_password?设置四个账号的演示密码: '
for demo_user in demo1 demo2 demo3 demo4; do
  account_result=$(printf '%s\n' "$demo_password" | ./bin/login \
    -config configs/login-01.local.yaml -create-user "$demo_user") || break
  demo_user_id=${account_result#UserID=}
  printf '%s: UserID=%s\n' "$demo_user" "$demo_user_id"
  ./bin/settlement -config configs/settlement-01.local.yaml \
    -init-wallet "$demo_user_id" -silver 10000 || break
done
unset demo_password
```

账号已有时，`-create-user` 会报错并保留原密码。如果命令中途停止，先在 MySQL 控制台查看已经创建的账号和 UserID。

```sql
SELECT CAST(username AS CHAR) AS username, user_id
FROM gsrdemo_login.accounts
WHERE username IN ('demo1', 'demo2', 'demo3', 'demo4')
ORDER BY username;
```

对已有账号，在终端按查到的 UserID 补跑钱包初始化。同一初始金额重复执行只返回原结果，改金额会拒绝。再把上面循环的账号列表改成尚未创建的账号，使用原演示密码继续。

```shell
read -r 'demo_user_id?查询到的 UserID: '
./bin/settlement -config configs/settlement-01.local.yaml -init-wallet "$demo_user_id" -silver 10000
```

### 4. 初始化地鼠检查点（仅地鼠需要）

MySQL、Redis 可用后，在 mole 尚未启动时执行检查点初始化。

```shell
./bin/mole -config configs/mole-01.local.yaml -init-accounting
```

地鼠配置必填 `room_id`。该命令在 `redis_key:NodeID` 创建版本 3 的零统计检查点，同一实例用同一份配置初始化和启动。重复执行沿用已有检查点。斗地主和麻将可跳过此步骤。

### 5. 按顺序启动服务节点

MySQL、Redis 先保持运行。**每个节点各用一个终端**，按下表顺序启动；确认当前节点没有启动报错，再启动下一个。

| 顺序 | 节点与职责 | 启动命令 | 默认地址 |
| --- | --- | --- | --- |
| 1 | login：密码认证 / Token 签发与校验 | `./scripts/dev.sh run login` | Cluster `127.0.0.1:19002` |
| 2 | online：保存在线位置 | `./scripts/dev.sh run online` | Cluster `127.0.0.1:19003` |
| 3 | settlement：余额校验和持久记账 | `./scripts/dev.sh run settlement` | Cluster `127.0.0.1:19005` |
| 4（地鼠） | mole-01：分桌、目标和命中计算 | `./scripts/dev.sh run mole` | Cluster `127.0.0.1:19004` |
| 4（斗地主） | landlord-01：随机凑桌、叫抢与出牌 | `./scripts/dev.sh run landlord` | Cluster `127.0.0.1:19007` |
| 4（定海麻将） | dhmj-01：四人凑桌、回合与局末结算 | `./scripts/dev.sh run dhmj` | Cluster `127.0.0.1:19008` |
| 5 | access-01：客户端接入和业务路由 | `./scripts/dev.sh run access` | Cluster `127.0.0.1:19001`；WS `127.0.0.1:7888` |
| 6（可选） | access-02：第二个接入实例 | `./bin/access -config configs/access-02.yaml` | Cluster `127.0.0.1:19006`；WS `127.0.0.1:7889` |

按要演示的游戏启动第 4 步对应的节点。多款游戏可同时运行，共用 login、online、settlement 和 access。麻将房间分值与 Redis 待结算键见 [dhmj-01.yaml](configs/dhmj-01.yaml)，客户端消息见[麻将协议](docs/PROTOCOL.md#16-定海麻将协议)。

首次运行时，在滚服控制台打开已启动游戏的默认房间。斗地主 `1001` 选择 `landlord-01`，定海麻将 `2001` 选择 `dhmj-01`，地鼠 `3001` 选择 `mole-01`。填写操作者，预检并确认。房间已有接客节点时，启动对应实例即可。 [本机控制台](http://127.0.0.1:7890/) · [开房与切换](nodes/online/README.md#滚服控制台)

settlement 提供 `settlement-write` 与 `settlement-read` 两个 Call 服务池。各池由多个串行 Service 并行处理不同请求，调用方统一 Call 池名。通过 `write_workers/read_workers/mysql_connections/mailbox_capacity` 分别调整写成员数、读成员数、数据库连接数和每成员邮箱容量；默认值、游戏调用及超时处理见 [Settlement 设计](docs/DESIGN.md#7-settlement并行执行与权威账务)。mole、landlord 通过 `settlement_node` 选择结算节点，默认 `settlement`；access 不直接调用结算，无此配置。其他结算实例在 `nodes.yaml` 配置并由游戏节点显式选择，共用权威 MySQL，不自动切换。

需要比较本机 Call 池的并行度、连接数、邮箱和批次时运行 `./scripts/dev.sh load settlement`；64 来源、并行数各三轮确认运行 `GSRDEMO_SETTLEMENT_POOL_CONFIRM=1 ./scripts/dev.sh load settlement`。测试使用真实本机专用 MySQL 与 Cluster Call，只清理自建样本，逐档核对余额、版本和唯一账务；延迟包含重试，计时排除节点启动。结果分别保存在 `.cache/settlement-pool-load.json` 与 `.cache/settlement-pool-confirm.json`，保留原始样本，参数选择还应比较尾延迟、重试和 MySQL 等待；测试不会改 YAML。样本适用边界见[并行与容量取舍](docs/DESIGN.md#92-并行与容量取舍)。

混合压测运行 `GSRDEMO_SETTLEMENT_MIXED_LOAD=1 ./scripts/dev.sh load settlement`，结果在 `.cache/settlement-mixed-load.json`。三个场景分别模拟常态、入场高峰和受控核查高峰，比例是可复现的演示假设。固定同一批工作量比较读写成员配比，分别记录写操作数/秒、查询数/秒、读写 P99、重试和数据库连接等待；读快照按余额/版本配对校验，结束后逐个钱包和唯一账务对账。该测试不会修改配置。

`run` 前台运行节点，优先读取 `configs/<节点>-01.local.yaml`，没有时读取对应 `.yaml`。mole 监听启动后会恢复 Redis 检查点，恢复成功才接纳玩家；全部服务正常运行后再启动客户端。日志在 `logs/<实例名>/`。

两个 access 共用同一个二进制，第二个实例另开终端执行表中命令。所有节点的地址表仍只维护 `configs/nodes.yaml`；各实例的配置文件、`instance` 和 `listen` 统一使用 `access-01`、`access-02`、`access-03` 等编号名称，不保留 `access` 路由别名。每个实例使用独立的 Cluster、WS 端口和日志目录；修改地址表后，重启所有节点以加载新路由。

### 6. 启动多个客户端

另开三个客户端终端，分别运行以下命令。每次输入第 3 步设置的密码；**不要让多个客户端使用同一个账号**，新登录会替换旧连接。

终端 A：

```shell
read -rs 'demo_password?demo1 密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js --username demo1 --hits 10
unset demo_password
```

终端 B：

```shell
read -rs 'demo_password?demo2 密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js --username demo2 --hits 10
unset demo_password
```

终端 C：

```shell
read -rs 'demo_password?demo3 密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js --username demo3 --hits 10
unset demo_password
```

客户端默认连接 `ws://127.0.0.1:7888/ws`，可用 `--url` 修改；`--hits` 为 1～100。每桌最多 3 人、9 洞，每秒产生一个目标、有效 2 秒。有效命中每锤扣 100 银子，返 0 或 198，各 50%。

同房滚服和 CLI 选房见[地鼠同房滚服](nodes/mole/README.md#同房滚服)和 [CLI 选房说明](typeclient/README.md)。

已启动第二接入时，可在终端 B 运行以下命令，代替上面的终端 B 命令，让三个账号跨接入进入同一张地鼠桌：

```shell
read -rs 'demo_password?demo2 密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js \
  --url ws://127.0.0.1:7889/ws --username demo2 --hits 10
unset demo_password
```

同账号可以从另一接入重新登录，服务端会替换旧连接；随后重新 Enter 获取快照和余额。CLI 不自动重连，跨接入替换、断线后重新登录及原 HitID 唯一入账由下方自动验收覆盖。

输出顺序为 `authenticated → login → enter → action → hit`，完成指定锤数后输出 `leave` 并退出。`hit` 是即时内存结果；CLI 不逐锤查询或等待财务入账，不再输出地鼠 `settlement` 事件。结算回执由服务端处理，有差异时主动推送 `balance_correction`，期间仍会收到 `snapshot`。CLI 退出不代表待确认操作已持久化。

密码认证仅获取平台 AccessToken；随后 CLI 使用 Token 登录并绑定 Online。Token 默认有效期 24 小时，Redis 保存摘要和到期时间；普通断线不撤销，校验不续期。Token/密码认证失败会返回错误并关闭当前连接。Login 配置支持 redis_url、redis_key、token_ttl_seconds；既有私密配置缺省使用本机 6379、gsrdemo:auth:token 和 86400 秒。

需要复用 Token 时，首次密码运行可在 node 命令末尾加 `--save-token-file .cache/demo1-token.json`。文件以 0600 权限新建，不覆盖已有文件，日志不输出 Token。以后无需 stdin 密码：

```shell
node typeclient/dist/index.js --token-file .cache/demo1-token.json --hits 3
```

Token 过期或 Redis 记录丢失后重新密码认证；不要提交凭据文件。普通客户端只连 access；生产接入使用 WSS，MAC 本身不加密 Token。

同桌玩家共享目标，同一目标只有一个玩家能命中。目标被抢走或过期时，CLI 输出 `miss`，刷新快照后继续寻找目标；`--hits` 只统计成功命中。每次等待/争抢预算默认 15 秒（`--timeout-ms` 更大时按该值，各次 RPC 另有超时）。超时、断线或其他错误仍停止，不自动重发结果未知的命中；保留输出中的 ActionID / HitID 供受控验收或管理核查；客户端不提供逐锤账务查询。

斗地主同样使用三个不同账号，在终端 A/B/C 分别将下面命令中的 `demo1` 改成 `demo1`、`demo2`、`demo3`。先启动 landlord 节点，再启动三个客户端：

```shell
read -rs 'demo_password?账号密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js --game landlord --username demo1
unset demo_password
```

默认仍连接 access-01；需要跨接入时，在终端 B 的 node 命令后添加 `--url ws://127.0.0.1:7889/ws`。客户端自动随机入桌、准备、叫抢地主、出牌/不出，等待整局结算后离开。发牌后等待 3 秒，地主首次领出及两家不出后重新领出前等待 0.5 秒，均由服务器开放轮次；叫抢各等待 10 秒，出牌 20 秒。出牌超时进入托管，托管时服务器自动叫抢和出牌。三人都不叫最多重发两次；再次无人叫地主回到等待阶段后，演示机器人自动重新准备。演示机器人使用简单单张策略，服务端仍校验全部普通牌型。

斗地主底分 10，每次抢地主、炸弹或王炸各翻倍。输出包含 `authenticated → login → landlord_enter → landlord_bid → landlord_action / landlord_event_play → landlord_settlement → landlord_leave`。`landlord_settlement` 携带本人的实际扣返、确认余额、版本和共同 OperationID。

使用同一房间号切换两台斗地主节点，见[同房滚服](nodes/landlord/README.md#同房滚服)。

#### 定海麻将四人演示

按第 5 步启动 login、online、settlement、dhmj 和 access。另开四个客户端终端执行以下命令，把 `--username` 的值分别设为 `demo1`、`demo2`、`demo3`、`demo4`。

```zsh
read -rs 'demo_password?演示账号密码: '
printf '%s\n' "$demo_password" | node typeclient/dist/index.js --game dhmj --username demo1
unset demo_password
```

CLI 自动准备，按牌桌事件更新手牌。能胡就胡，其余响应选择过，再按服务端轮次出牌。事件缺号、等待更新超时或动作结果未知时恢复快照。同一轮次或响应窗口的自动动作只提交一次。收到 `dhmj_settlement` 时打印本人实扣手续费、实付、实收、余额和版本，接着离桌并输出 `dhmj_leave`。

跨节点切换与选房见[麻将同房滚服](nodes/dhmj/README.md#同房滚服)和 [CLI 选房说明](typeclient/README.md)。

斗地主和麻将的原牌桌仍在时，会继续重试已保存的结算请求，并向在线玩家推送本人结果。掉线玩家可在原座位仍保留时重登取快照。游戏节点重启后只补交已保存的账务请求，旧牌桌、手牌和个人回执的恢复边界见[持久化与故障汇总](docs/DESIGN.md#8-持久化与故障边界汇总)。

### 7. 停止演示

地鼠 CLI 的 `leave` 只表示玩法退出；停服前由受控验收或管理员集中确认本次操作已入账。斗地主和麻将分别等待 `landlord_settlement`、`dhmj_settlement`。然后在各服务终端按 Ctrl-C，顺序为 **access → mole / landlord / dhmj → settlement → online → login**，最后按需停止 Redis 和 MySQL。保留 Redis 持久化数据供下次恢复；尚未保存到 Redis 的内存命中或局末结果不保证崩溃恢复。

## 开发与验证

| 操作 | 命令 |
| --- | --- |
| 全部 Go test/vet 与 TS 编译/单测 | `./scripts/dev.sh check` |
| 仅检查或构建一个节点 | `./scripts/dev.sh check access` / `./scripts/dev.sh build access` |
| 重新生成 Go / TS 业务协议 | `./scripts/dev.sh generate access` |
| 重新生成 Service RPC 契约 | `./scripts/dev.sh generate rpc` |
| TS 客户端单测 | `npm --prefix typeclient test` |

测试按行为归属组织：纯规则用例就近放在被测文件对应的 `*_test.go`，`*_cluster_test.go` 验证节点调用契约，`*_live_test.go` / `*_process_test.go` 验证真实存储或进程协作，`*_load_test.go` 提供显式启用的容量样本。共享启动与后端替身放在 `*_fixture_test.go`。不同层只保留各自特有的失败边界，避免重复验证同一成功流程。

地鼠入场的可选内存基准：`GOWORK=off go -C nodes/mole test -run '^$' -bench '^BenchmarkMoleEnterFullTables$' -benchmem`。它比较不同满桌数量下的一次入场再离开，仅包含内存路径，不包含广播、通信或存储，不能据此推算真实在线容量。

斗地主选桌的可选内存基准：`GOWORK=off go -C nodes/landlord test -run '^$' -bench '^BenchmarkLandlordResolveFullTables$' -benchmem`。比较不同满桌数量下的一次预留再释放，不包含牌桌 Service 创建、通信或存储。

地鼠单 owner 的可选容量样本：`./scripts/dev.sh load mole`，结果写入 `.cache/mole-owner-load.json`。四档样本的输入、指标与适用边界见[并行与容量取舍](docs/DESIGN.md#92-并行与容量取舍)；只需本地 TCP，不访问 Redis/MySQL，也不启动 WebSocket 客户端。默认 `check` 跳过该测试。

协议定义在 [game.proto](nodes/access/proto/demo/v1/game.proto)，生成产物入库。需要编辑器 workspace 时执行 `cp go.work.example go.work`，编辑器的 Go SDK 同样须为 1.24+。

`generate access` 使用项目锁定的 GSR v1.0.5 构建消息目录生成器。新版声明支持 `proto3 optional`，Buf 可以正常处理这类字段。麻将协议用可选座位字段区分省略和座位 `0`。

公开 Service 的 RPC 名称与命令在对应 Service 文件中维护，生成到 `common/rpc/<service>/commands.gen.go` 并入库；修改源定义后执行 `generate rpc`。`check` 会只读核对生成结果，缺失、过期或多余的生成文件都会报错。定义方式见 [Service 命令与共享契约](docs/GO-CODE-STYLE.md#331-service-命令与共享契约)，当前入口见 [Service 契约与寻址](docs/DESIGN.md#23-service-契约与寻址)。

RPC 契约生成与客户端协议生成是两个入口，生成后仍需验证实际 Handler 与业务调用链。

### 真实进程验收

进程用例读取本机 login 和 settlement 的专用 MySQL 配置，自行创建临时账号、钱包、游戏配置和 Redis 进程。先安装依赖、建表并确保 `redis-server` 和 `redis-cli` 可用。每次验收前构建节点和客户端，确保同一版协议。用例退出时回收自己启动的节点及 Redis，并清理测试数据。

```shell
./scripts/dev.sh build
GOWORK=off GSRDEMO_ACCESS_PROCESSES=1 go -C nodes/access test -count=1 \
  -run '^TestAccess(ThreeClientsLiveMySQL|TwoNodesReconnectLiveMySQL|LandlordThreeClientsLiveMySQL|FourDhmjClientsLiveMySQL|DhmjSettlementOutageLiveMySQL|CLITargetRefusalAndUnknownResult|CLITokenFileAuthentication)$' -v -timeout=5m
```

只跑某款游戏时，可替换上面的 `-run`。

| 游戏 | `-run` 筛选 | 验收场景 |
| --- | --- | --- |
| 地鼠 | `'^TestAccessThreeClientsLiveMySQL$'` | 三人同桌、命中及入账核对 |
| 斗地主 | `'^TestAccessLandlordThreeClientsLiveMySQL$'` | 三人打牌、全离线托管与结算 |
| 定海麻将 | `'^TestAccess(FourDhmjClients\|DhmjSettlementOutage)LiveMySQL$'` | 四人打牌、结算中断与恢复 |

只复跑麻将四人全离线到入账时，使用 `-run '^TestAccessDhmjSettlementOutageLiveMySQL$/^全员离线托管结算$'`。

### 同房滚服验收

以斗地主为例的业务目的、状态变化和 API 调用见[同房滚服设计与调用链](docs/ROOM-ROLLOUT.md)。

手工演示三款游戏的首次开房、切换与排空，见[滚服控制台](nodes/online/README.md#滚服控制台)。运行 `./scripts/dev.sh check online` 可先检查房号、实例租约、切换与排空规则，相关用例用 `redis-server` 启动临时 Redis。

构建节点和客户端后，运行以下命令执行真实 MySQL 滚服验收。

```shell
GOWORK=off GSRDEMO_ACCESS_PROCESSES=1 go -C nodes/access test -count=1 \
  -run '^TestAccess(Mole|Landlord|Dhmj)RollingRoomLiveMySQL$' -v -timeout=5m .
```

滚服用例沿用上节的进程启动与清理方式。各用例的覆盖范围见[设计文档](docs/DESIGN.md#91-行为覆盖入口)。

## 源码与文档

每个节点是 `nodes/<角色>` 下的独立 Go module；共享配置在 `common/model`，客户端在 `typeclient`；节点间直接使用 GSR Call/Send。构建依赖发布的 GSR v1.0.5。

- 接入与身份：[Access](nodes/access/README.md)、[Login](nodes/login/README.md)、[Online](nodes/online/README.md)。
- 游戏与账务：[打地鼠](nodes/mole/README.md)、[斗地主](nodes/landlord/README.md)、[定海麻将](nodes/dhmj/README.md)、[Settlement](nodes/settlement/README.md)。
- 客户端：[TypeScript CLI](typeclient/README.md)。

- 节点间 Call：见 [Agent 登录](nodes/access/agent_login.go)、[Mole 查询 Online](nodes/mole/roomservice.go)。
- 结算与推送：见 [结算池组装](nodes/settlement/main_service.go)、[结算池成员](nodes/settlement/settlementwriteservice.go)、[地鼠批次提交](nodes/mole/molesubmissionservice.go)、[斗地主局末结算](nodes/landlord/roundsettlement.go)和[地鼠接入组件](nodes/access/commole.go)。
- [业务协议](docs/PROTOCOL.md)、[设计与恢复边界](docs/DESIGN.md)、[Go 代码规范](docs/GO-CODE-STYLE.md)、[工作规则](AGENTS.md)。
- [GSR 游戏业务教程](docs/gsr-game-business.html)支持离线浏览、分步讲解、讲者备注和打印 PDF。
- 容量测试入口及适用边界见 [并行与容量取舍](docs/DESIGN.md#92-并行与容量取舍)，不属于运行 Demo 的必需步骤。
