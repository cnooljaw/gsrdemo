# Dhmj · 四人定海麻将

Access 先 Call 房间服务 `dhmj` 取得牌桌地址，再直接 Call 本桌入座、准备、操作和离桌。客户端使用[公共桌协议](../../docs/PROTOCOL.md#13-公共桌协议)。

- [roomservice.go](roomservice.go) 的 `roomService` 管理房间内的牌桌路由和入座预留，调用 [common/table](../../common/table/directory.go) 选桌。
- [tableseats.go](tableseats.go) 管理真实座位、准备与当前登录。[attackservice.go](attackservice.go) 推进对局并按座位向 Agent 发送事件。局中离开转托管，重登更新原座并解除托管。
- [scoring.go](scoring.go) 计算理论付款。[roundsettlement.go](roundsettlement.go) 先保存原请求再 Call 结算写池，牌桌确认后直接推送个人回执，并保留离线座位供重登。
- [main_service.go](main_service.go) 登记和续约实例。同一 NodeID 用原配置重启后取得新实例 ID，再补交本节点 Redis 日志中已保存的结算。
- [room_lifecycle.go](room_lifecycle.go) 核对 Online 的房间分配并跟踪旧桌排空。节点配置必填 `room_id`，[默认实例](../../configs/dhmj-01.yaml)使用房间 2001。玩家省略入桌请求的房号时进入 Online 配置的默认房。

[麻将设计](../../docs/DESIGN.md#10-定海麻将随机房与局末结算) · [运行方式](../../README.md#定海麻将四人演示)

## 同房滚服

构建麻将节点后，在各自终端用 `bin/dhmj -config configs/dhmj-02.yaml` 和 `bin/dhmj -config configs/dhmj-03.yaml` 启动两个实例。在 [Online 滚服控制台](../online/README.md#滚服控制台)选择「定海麻将 2001」，预检目标节点后确认切换。
