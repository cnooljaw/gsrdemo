package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDhmjConfigRequiresRoom 保护单节点也必须配置有效房号。
func TestDhmjConfigRequiresRoom(t *testing.T) {
	config, err := loadDhmjConfig("../../configs/dhmj-01.yaml")
	if err != nil || config.RoomID != "2001" || config.Node.Listen != "dhmj-01" {
		t.Fatalf("默认实例配置未加载：房号=%q 节点=%q %v", config.RoomID, config.Node.Listen, err)
	}
	dir := t.TempDir()
	routes := "nodes:\n  dhmj: 127.0.0.1:19008\n  online: 127.0.0.1:19003\n  settlement: 127.0.0.1:19005\n"
	if err := os.WriteFile(filepath.Join(dir, "nodes.yaml"), []byte(routes), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "dhmj.yaml")
	base := "instance: dhmj-01\nlisten: dhmj\nnodes_file: nodes.yaml\nlog_directory: logs\n"
	for _, room := range []string{"", "room_id: \" \"\n"} {
		if err := os.WriteFile(path, []byte(base+room), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadDhmjConfig(path); err == nil || !strings.Contains(err.Error(), "room_id") {
			t.Fatalf("缺少有效房号时未拒绝启动：%v", err)
		}
	}
}
