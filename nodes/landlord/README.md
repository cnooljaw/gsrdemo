# Landlord · 三人斗地主

房间服务 `landlord` 负责随机选桌和成员路由，每桌由独立 AttackService 串行裁决。Access 按房间服务返回的 ServiceName 访问牌桌，并用 TableID 校验快照与推送。

- [roomservice.go](roomservice.go) 的 `roomService` 管理牌桌注册，通过 [common/table](../../common/table/directory.go) 维护选桌、入座预留和目录回收。[attackservice.go](attackservice.go) 管理牌局和轮次。局中离开保留座位并托管，重登自动解除。
- [attackgame.go](attackgame.go) 和 [cards.go](cards.go) 实现叫抢、出牌与牌型规则。[landlordpulse.go](landlordpulse.go) 驱动到期动作，[landlordevents.go](landlordevents.go) 组织同桌事件。
- [roundsettlement.go](roundsettlement.go) 在局末生成原结算请求并调用结算写池。[landlordjournal.go](landlordjournal.go) 保存待确认请求，供失败重试或节点重启后补交。

[斗地主设计](../../docs/DESIGN.md#6-斗地主牌桌与局末结算) · [运行方式](../../README.md#运行-demo)

## 同房滚服

启动配置必须包含 `room_id`。默认实例使用 [landlord-01.yaml](../../configs/landlord-01.yaml) 中的房间 1001。

先启动 login、online、settlement、access 并构建斗地主二进制。在独立终端启动房间 1001 的 `landlord-02`。首次开房传修订号 0，已有房间先用 `-room-status` 获取当前修订号。

```sh
bin/landlord -config configs/landlord-02.yaml
```

```sh
bin/landlord -config configs/landlord-02.yaml -switch-room 0
```

玩家用 `--game landlord --room 1001` 进入。需要滚服时，在另一终端用 `bin/landlord -config configs/landlord-03.yaml` 启动新节点。确认就绪后读取修订号。若当前返回 1，执行以下切换。

```sh
bin/landlord -config configs/landlord-03.yaml -room-status
bin/landlord -config configs/landlord-03.yaml -switch-room 1 -operator ops
bin/landlord -config configs/landlord-02.yaml -node-status
```

切换会记录 `-operator`，默认值为 `landlord-cli`。`-node-status` 输出配置节点的 JSON 快照，包含实例和等待、进行中、待结算、清理中的桌数。

旧节点确认所有桌和待结算记录已清理后，向 Online 保存排空完成时间再退出。节点退出后可在[滚服控制台](../online/README.md#滚服控制台)查看该时间。

如果切换结果未知，先用 `-room-status` 核对目标和修订号。两台机器部署时，所有实例的 `nodes_file` 要能解析两个 NodeID 的实际监听地址，两节点使用同一房间号，分别保留自己的日志和进程锁目录。旧节点按[设计](../../docs/DESIGN.md#41-同房间滚服)自动排空。

## 两间房独立接客

房间 `1002` 有 [landlord-04](../../configs/landlord-04.yaml) 和 [landlord-05](../../configs/landlord-05.yaml) 两个候选节点。运行 `bin/landlord -config configs/landlord-04.yaml`，在控制台打开「斗地主 1002」，预检并指定它接客。CLI 通过 `--game landlord --room 1002` 选这个房间，省略房号进入默认房 `1001`。滚服时运行 `bin/landlord -config configs/landlord-05.yaml`，在 `1002` 内按该房当前修订号预检并切换。
