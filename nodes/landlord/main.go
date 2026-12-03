package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	"github.com/cnooljaw/gsrdemo/common/model"
	"github.com/redis/go-redis/v9"
)

type landlordConfig struct {
	RoomID         string           `yaml:"room_id"`
	SettlementNode string           `yaml:"settlement_node"`
	Node           model.NodeConfig `yaml:",inline"`
	RedisURL       string           `yaml:"redis_url"`
	RedisKey       string           `yaml:"redis_key"`
}

func loadLandlordConfig(path string) (landlordConfig, error) {
	var config landlordConfig
	if err := model.ReadYAMLFile(path, &config); err != nil {
		return config, err
	}
	listen := config.Node.Listen
	if !validIdentity(listen) || len(listen) > 95 || strings.ContainsAny(listen, "/\\") ||
		(listen != landlordName && (!strings.HasPrefix(listen, landlordName+"-") || config.RoomID == "")) ||
		(config.RoomID != "" && !validIdentity(config.RoomID)) {
		return config, errors.New("斗地主多节点配置需要 landlord-* 监听名和 room_id")
	}
	node, err := model.ResolveNodeConfig(config.Node, path, listen)
	if err != nil {
		return config, err
	}
	config.Node = node
	if config.SettlementNode == "" {
		config.SettlementNode = "settlement"
	}
	if node.Nodes[config.SettlementNode] == "" {
		return config, errors.New("settlement_node must exist in nodes_file")
	}
	if node.Nodes["online"] == "" || config.RedisKey == "" {
		return config, errors.New("online, settlement and redis_key are required")
	}
	if _, err := redis.ParseURL(config.RedisURL); err != nil {
		return config, errors.New("invalid redis_url")
	}
	return config, nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (result error) {
	path := flag.String("config", "", "节点 YAML 配置文件")
	roomStatus := flag.Bool("room-status", false, "读取房间当前接客节点和修订号")
	nodeStatus := flag.Bool("node-status", false, "读取配置节点的房间状态和排空进度")
	switchRoom := flag.String("switch-room", "", "按指定修订号将房间切到配置中的节点")
	operator := flag.String("operator", "landlord-cli", "切换记录中的操作者")
	flag.Parse()
	config, err := loadLandlordConfig(*path)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	nodes := map[cluster.NodeID]string{}
	for name, address := range config.Node.Nodes {
		nodes[cluster.NodeID(name)] = address
	}
	if *roomStatus || *nodeStatus || *switchRoom != "" {
		return runRoomAdmin(ctx, gsr.ClusterConfig{Nodes: nodes}, config, *roomStatus, *nodeStatus, *switchRoom, *operator)
	}
	options, err := redis.ParseURL(config.RedisURL)
	if err != nil {
		return errors.New("invalid redis_url")
	}
	options.Protocol, options.DisableIdentity, options.ContextTimeoutEnabled = 2, true, true
	options.MaxRetries = -1
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = time.Second, time.Second, time.Second
	client := redis.NewClient(options)
	defer func() { result = errors.Join(result, client.Close()) }()
	key := config.RedisKey
	if config.RoomID != "" {
		key += ":" + config.Node.Listen
	}
	journal := landlordJournal{client: client, key: key}
	process, err := gamenode.Open(config.Node.LogDirectory, config.Node.Listen)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, process.Close()) }()
	runContext, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	err = gsr.Run(runContext, gsr.Config{Logging: logging.Config{Directory: config.Node.LogDirectory}, Cluster: gsr.ClusterConfig{Nodes: nodes}},
		&mainService{node: cluster.NodeID(config.Node.Listen), roomID: config.RoomID, settlementNode: cluster.NodeID(config.SettlementNode), journal: journal, process: process, stop: fail})
	if cause := context.Cause(runContext); cause != nil && !errors.Is(cause, context.Canceled) {
		return errors.Join(err, cause)
	}
	return err
}
