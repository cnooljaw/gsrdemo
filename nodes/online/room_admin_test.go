package main

import "testing"

// TestRoomAdminAllowsSameIDAcrossGames 保护两个游戏可配置同号房间，每个游戏内房间号唯一。
func TestRoomAdminAllowsSameIDAcrossGames(t *testing.T) {
	const room = "1001"
	config := roomAdminConfig{
		Address: "127.0.0.1:7890",
		Rooms: []roomAdminRoom{
			{Game: "landlord", ID: room, Nodes: []string{"landlord-02"}},
			{Game: "dhmj", ID: room, Nodes: []string{"dhmj-02"}},
		},
	}
	nodes := map[string]string{"landlord-02": "127.0.0.1:19009", "dhmj-02": "127.0.0.1:19011"}
	if err := config.validate(nodes); err != nil {
		t.Fatalf("两个游戏的同号房间应当可以同时配置：%v", err)
	}
	config.Rooms = append(config.Rooms, config.Rooms[1])
	if err := config.validate(nodes); err == nil {
		t.Fatal("接受了同一游戏重复的房间")
	}
}
