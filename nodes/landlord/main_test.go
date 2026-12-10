package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLandlordConfig 保护本节点必须配置房号和 Redis，并使用共享节点表。
func TestLandlordConfig(t *testing.T) {
	config, err := loadLandlordConfig("../../configs/landlord-01.yaml")
	if err != nil || config.Node.Listen != "landlord-01" || config.RoomID != "1001" || config.RedisKey != "gsrdemo:landlord:pending" {
		t.Fatalf("config: %+v %v", config, err)
	}
	directory := t.TempDir()
	nodes := filepath.Join(directory, "nodes.yaml")
	if err := os.WriteFile(nodes, []byte("nodes:\n  landlord: 127.0.0.1:19007\n  online: 127.0.0.1:19003\n  settlement: 127.0.0.1:19005\n"), 0600); err != nil {
		t.Fatal(err)
	}
	body := "instance: landlord-01\nlisten: landlord\nroom_id: \"1001\"\nnodes_file: nodes.yaml\nlog_directory: logs\nredis_url: redis://127.0.0.1:6379/0\nredis_key: test:landlord\n"
	path := filepath.Join(directory, "landlord.yaml")
	for _, room := range []string{"", "room_id: \" \"\n"} {
		if err := os.WriteFile(path, []byte(strings.Replace(body, "room_id: \"1001\"\n", room, 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadLandlordConfig(path); err == nil || !strings.Contains(err.Error(), "room_id") {
			t.Fatalf("缺少有效房号时未拒绝启动: %v", err)
		}
	}
	for _, invalid := range []string{body + "mysql_dsn: forbidden\n", strings.Replace(body, "redis_key: test:landlord", "redis_key: ''", 1), strings.Replace(body, "redis://127.0.0.1:6379/0", "not-a-redis-url", 1)} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadLandlordConfig(path); err == nil {
			t.Fatal("invalid config accepted")
		}
	}
}

// TestLandlordSettlementNodeConfig 保护业务可以仅配置非默认结算节点，缺失目标时明确拒绝启动。
func TestLandlordSettlementNodeConfig(t *testing.T) {
	directory := t.TempDir()
	nodes := "nodes:\n  landlord: 127.0.0.1:19004\n  online: 127.0.0.1:19003\n  settlement-02: 127.0.0.1:29005\n"
	if err := os.WriteFile(filepath.Join(directory, "nodes.yaml"), []byte(nodes), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "landlord.yaml")
	base := "instance: landlord-01\nlisten: landlord\nroom_id: \"1001\"\nnodes_file: nodes.yaml\nlog_directory: logs\nredis_url: redis://127.0.0.1:6379/0\nredis_key: test:landlord\n"
	for _, target := range []string{"settlement-02", "missing"} {
		if err := os.WriteFile(path, []byte(base+"settlement_node: "+target+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		config, err := loadLandlordConfig(path)
		if target == "settlement-02" {
			if err != nil || config.SettlementNode != target {
				t.Fatalf("目标未保留: %+v %v", config, err)
			}
		} else if err == nil {
			t.Fatal("缺失目标被静默回退")
		}
	}
}
