# Mole · 打地鼠

地鼠使用[公共桌协议](../../docs/PROTOCOL.md#13-公共桌协议)入桌即玩。每次命中先返回即时结果和可用银子，再后台归批入账。MoleService 串行持有桌、成员、目标和内存账，结算服持有权威余额。

- [roomservice.go](roomservice.go) 的 `roomService` 核对当前登录和账号占用，缺余额时查询结算读池。离桌有待入账命中时，等本人结清后再释放账号占用。
- [moleservice.go](moleservice.go) 处理入桌、命中和离开。离开立即离桌，已接纳的命中继续结算。[attackgame.go](attackgame.go) 实现目标与命中规则，[molespawn.go](molespawn.go) 推进目标刷新。
- [moleaccounting.go](moleaccounting.go) 维护显示余额、待确认扣返和在途批次。[molesubmissionservice.go](molesubmissionservice.go) 保存原批次、调用结算写池并交回回执，余额有变化时由玩法侧校正。

同机重启沿用同一份配置和 `log_directory`。该目录内以 NodeID 命名的锁和实例文件用于立即接管，例如 `mole-01-process.lock` 与 `mole-01-instance`。 [重启与停服](../../docs/DESIGN.md#51-规则与状态归属)

[地鼠设计](../../docs/DESIGN.md#5-地鼠即时玩法与后台入账) · [运行方式](../../README.md#运行-demo)

## 同房滚服

[mole-02](../../configs/mole-02.yaml) 与 [mole-03](../../configs/mole-03.yaml) 共用示例房间 3001。首次运行时分别用各自配置执行 `-init-accounting`，再去掉该参数启动，例如 `bin/mole -config configs/mole-02.yaml`。启动后在控制台选择「打地鼠 3001」，预检目标节点并确认切换。 [滚服控制台](../online/README.md#滚服控制台)
