# TypeScript CLI · 游戏演示客户端

CLI 通过 Access 登录，优先按照 `resume_game` 恢复原桌；没有恢复提示时按 `--game` 运行地鼠、斗地主或定海麻将。入桌回包提示仍占用其他游戏时，CLI 显示原游戏名。原座已消失时提示重新选择。两种提示都会结束本次运行，由玩家决定接下来的操作。

通过 `--game` 和 `--room` 选择已开房的游戏。示例使用 `--game landlord --room 1001`、`--game dhmj --room 2001` 和 `--game mole --room 3001`。重登沿用原占用的房间和节点。地鼠的 `enter.snapshot.roomId` 及牌类的入桌事件均显示服务端返回的实际房间号。

- [src/index.ts](src/index.ts) 解析参数、完成认证与登录，并运行地鼠演示或转交牌类流程。
- [src/client.ts](src/client.ts) 处理 WebSocket、请求关联和推送分发。[src/secure_auth.ts](src/secure_auth.ts) 实现传输认证。UserID、银子和序号使用 `bigint`。
- [src/landlord.ts](src/landlord.ts) 与 [src/dhmj.ts](src/dhmj.ts) 各自提交牌类玩法动作。三个游戏通过 [src/table.ts](src/table.ts) 共用桌生命周期请求。[src/landlord_state.ts](src/landlord_state.ts) 与 [src/dhmj_state.ts](src/dhmj_state.ts) 按序应用事件，缺号时请求快照。结算直接使用本人回执。

[客户端协议](../docs/PROTOCOL.md#1-客户端-cs-协议) · [运行方式](../README.md#6-启动多个客户端) · [构建与测试](../README.md#开发与验证)
