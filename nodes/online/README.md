# Online · 登录位置与游戏占用

OnlineService 管理内存中的当前连接位置，以及 Redis 中的账号游戏占用。游戏节点仍拥有真实座位和牌局。

- [onlineservice.go](onlineservice.go) 注册登录位置与占用命令；新绑定返回旧位置，Access 据此通知旧 Agent 退出。
- [gameclaims.go](gameclaims.go) 原子取得占用、按占用身份释放；占用命令还未接到游戏链路。

[状态与重启边界](../../docs/DESIGN.md#4-online-位置目录) · [命令契约](../../docs/PROTOCOL.md#23-online登录位置与游戏占用) · [运行方式](../../README.md#运行-demo)
