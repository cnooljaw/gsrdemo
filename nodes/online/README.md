# Online · 登录位置与游戏占用

OnlineService 管理内存中的当前连接位置，以及 Redis 中的账号游戏占用、节点租约和房间接客分配。游戏节点仍拥有真实座位和牌局。

- [onlineservice.go](onlineservice.go) 注册登录位置与占用命令；新绑定返回旧位置，Access 据此通知旧 Agent 退出。
- [gameclaims.go](gameclaims.go) 原子取得占用、按占用身份释放。
- [gamerooms.go](gamerooms.go) 核对房间修订号和目标实例，保存接客节点与最近一次切换记录。

[状态与重启边界](../../docs/DESIGN.md#4-online-位置目录) · [命令契约](../../docs/PROTOCOL.md#23-online登录位置与游戏占用) · [运行方式](../../README.md#运行-demo)

## 滚服控制台

通过默认配置启动 Online 后，打开 [本机滚服控制台](http://127.0.0.1:7890/)。

默认配置列出斗地主 1001、定海麻将 1001 和打地鼠 1001。先按游戏运行说明启动目标节点，再选择对应游戏的房间，预检并确认切换。页面自动刷新牌局、待结算和排空进度。打地鼠同时显示待确认命中与保留占用数。切换回执未知时，先核对页面上的接客节点和修订号。 [斗地主](../landlord/README.md#同房滚服) · [定海麻将](../dhmj/README.md#同房滚服) · [打地鼠](../mole/README.md#同房滚服)

`room_admin` 按游戏和房间号配置候选节点。不同游戏可以使用相同房间号。监听仅开放在回环地址，跨机器操作可通过 SSH 转发到 Online 所在主机。
