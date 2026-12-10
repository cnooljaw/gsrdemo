# Settlement · 权威账务

游戏节点提交已算好的银子变动，Settlement 在 MySQL 中保存钱包、流水和回执，按操作身份保证重试幂等。

- [main_service.go](main_service.go) 在 `settlement` 节点开放读写两个 GSR Service 池。写请求 Call `settlement-write`，余额和核查请求 Call `settlement-read`。池成员各自串行，共享 MySQL 连接池。
- [settlementwriteservice.go](settlementwriteservice.go) 校验并提交写请求。[settlementstore.go](settlementstore.go) 在事务内核对原操作、锁定钱包并保存流水和回执。
- [settlementgroup.go](settlementgroup.go) 执行多人扣返、余额封顶和手续费规则。[settlementreadservice.go](settlementreadservice.go) 提供准入余额查询和受控的账务查询。写入结果未知时由游戏按原请求重试。

[账务设计](../../docs/DESIGN.md#7-settlement并行执行与权威账务) · [协议](../../docs/PROTOCOL.md#28-通用银子结算接口) · [运行方式](../../README.md#运行-demo)
