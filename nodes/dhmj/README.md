# Dhmj · 四人定海麻将

Access 先 Call 目录取得牌桌地址，再直接 Call 本桌入座、准备、操作和离桌。客户端使用[公共桌协议](../../docs/PROTOCOL.md#13-公共桌协议)。

- [directory.go](directory.go) 注册等待桌、核对消息来源，调用 [common/table](../../common/table/directory.go) 选桌和维护入座预留。
- [tableseats.go](tableseats.go) 管理真实座位、准备与当前登录。[attackservice.go](attackservice.go) 推进对局并按座位向 Agent 发送事件。局中离开转托管，重登更新原座并解除托管。
- [scoring.go](scoring.go) 计算理论付款。[roundsettlement.go](roundsettlement.go) 先保存原请求再 Call 结算写池，牌桌确认后直接推送个人回执，并保留离线座位供重登。
- [main_service.go](main_service.go) 登记与续约实例，重启时补交已保存的结算。同一实例重启沿用原 `log_directory` 和 Redis 日志。
- [room_lifecycle.go](room_lifecycle.go) 核对 Online 的房间分配并跟踪旧桌排空。[dhmj-02](../../configs/dhmj-02.yaml) 和 [dhmj-03](../../configs/dhmj-03.yaml) 共用示例房间 2001，各自维护待结算日志。固定节点演示可省略入桌请求的 `room_id`。

[麻将设计](../../docs/DESIGN.md#10-定海麻将随机房与局末结算) · [运行方式](../../README.md#定海麻将四人演示)

## 同房滚服

构建麻将节点后，在各自终端用 `bin/dhmj -config configs/dhmj-02.yaml` 和 `bin/dhmj -config configs/dhmj-03.yaml` 启动两个实例。在 [Online 滚服控制台](../online/README.md#滚服控制台)选择「定海麻将 2001」，预检目标节点后确认切换。
