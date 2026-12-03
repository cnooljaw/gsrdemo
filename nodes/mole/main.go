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

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type moleConfig struct {
	SettlementNode string           `yaml:"settlement_node"`
	Node           model.NodeConfig `yaml:",inline"`
	RoomID         string           `yaml:"room_id"`
	RedisURL       string           `yaml:"redis_url"`
	RedisKey       string           `yaml:"redis_key"`
}

func loadMoleConfig(path string) (moleConfig, error) {
	var config moleConfig
	if path == "" {
		return config, errors.New("config path is required")
	}
	if err := model.ReadYAMLFile(path, &config); err != nil {
		return config, err
	}
	listen := config.Node.Listen
	if !validMoleIdentifier(listen) || len(listen) > 95 || strings.ContainsAny(listen, "/\\") ||
		(listen != moleServiceName && (!strings.HasPrefix(listen, moleServiceName+"-") || config.RoomID == "")) ||
		(config.RoomID != "" && !validMoleIdentifier(config.RoomID)) {
		return config, errors.New("地鼠多节点配置需要 mole-* 监听名和 room_id")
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
	if node.Nodes["online"] == "" {
		return config, errors.New("online route is required")
	}
	if strings.TrimSpace(config.RedisURL) == "" || strings.TrimSpace(config.RedisKey) == "" {
		return config, errors.New("redis_url and redis_key are required")
	}
	if _, err := redis.ParseURL(config.RedisURL); err != nil {
		return config, errors.New("invalid redis_url")
	}
	return config, nil
}

func newMoleRedis(rawURL string) (*redis.Client, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("invalid redis_url")
	}
	options.Protocol, options.DisableIdentity, options.ContextTimeoutEnabled = 2, true, true
	options.MaxRetries = -1
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = time.Second, time.Second, time.Second
	return redis.NewClient(options), nil
}

func run() (result error) {
	path := flag.String("config", "", "节点 YAML 配置文件")
	initialize := flag.Bool("init-accounting", false, "显式创建零统计检查点并退出，已有状态不覆盖")
	flag.Parse()
	config, err := loadMoleConfig(*path)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	client, err := newMoleRedis(config.RedisURL)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, client.Close()) }()
	key := config.RedisKey
	if config.RoomID != "" {
		key += ":" + config.Node.Listen
	}
	checkpoint := moleCheckpoint{client: client, key: key}
	if *initialize {
		wait, stop := context.WithTimeout(ctx, moleCallTimeout)
		defer stop()
		return checkpoint.initialize(wait, molePool{})
	}
	process, err := gamenode.Open(config.Node.LogDirectory, config.Node.Listen)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, process.Close()) }()

	nodes := make(map[cluster.NodeID]string, len(config.Node.Nodes))
	for name, address := range config.Node.Nodes {
		nodes[cluster.NodeID(name)] = address
	}
	runContext, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	err = gsr.Run(runContext, gsr.Config{
		Logging: logging.Config{Directory: config.Node.LogDirectory},
		Cluster: gsr.ClusterConfig{Nodes: nodes},
	}, NewMain(cluster.NodeID(config.Node.Listen), cluster.NodeID(config.SettlementNode), config.RoomID, checkpoint, fail, process))
	if cause := context.Cause(runContext); cause != nil && !errors.Is(cause, context.Canceled) {
		return errors.Join(err, cause)
	}
	return err
}
