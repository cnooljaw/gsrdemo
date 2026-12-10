# TypeScript CLI · 游戏演示客户端

CLI 通过 Access 登录，有 `resume_game` 提示时仅恢复原座，否则按 `--game` 入桌。若入桌回包返回 `resume_game` 或 `original_table_gone`，CLI 打印原游戏或原座消失提示，然后结束本次运行。接入自己的客户端时，按[公共桌协议](../docs/PROTOCOL.md#13-公共桌协议)处理这两种响应。

通过 `--game` 进入该游戏已开好的默认房间，也可用 `--room` 显式选房。示例房号为斗地主 `1001`、定海麻将 `2001`、地鼠 `3001`。重登沿用原占用的房间和节点。地鼠的 `enter.snapshot.roomId` 及牌类的入桌事件均显示服务端返回的实际房间号。

- [src/index.ts](src/index.ts) 解析参数、完成认证与登录，并运行地鼠演示或转交牌类流程。
- [src/client.ts](src/client.ts) 处理 WebSocket、请求关联和推送分发。[src/secure_auth.ts](src/secure_auth.ts) 实现传输认证。UserID、银子和序号使用 `bigint`。
- [src/landlord.ts](src/landlord.ts) 与 [src/dhmj.ts](src/dhmj.ts) 各自提交牌类玩法动作。三个游戏通过 [src/table.ts](src/table.ts) 共用桌生命周期请求。[src/landlord_state.ts](src/landlord_state.ts) 与 [src/dhmj_state.ts](src/dhmj_state.ts) 按序应用事件，缺号时请求快照。结算直接使用本人回执。

[客户端协议](../docs/PROTOCOL.md#1-客户端-cs-协议) · [运行方式](../README.md#6-启动多个客户端) · [构建与测试](../README.md#开发与验证)
