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

type dhmjConfig struct {
	Node     model.NodeConfig `yaml:",inline"`
	Room     roomRules        `yaml:"room"`
	RoomID   string           `yaml:"room_id"`
	RedisURL string           `yaml:"redis_url"`
	RedisKey string           `yaml:"redis_key"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func loadDhmjConfig(path string) (dhmjConfig, error) {
	config := dhmjConfig{Room: defaultRoomRules, RedisURL: "redis://127.0.0.1:6379/0", RedisKey: "gsrdemo:dhmj:pending"}
	if err := model.ReadYAMLFile(path, &config); err != nil {
		return config, err
	}
	listen := config.Node.Listen
	if !validIdentity(listen) || len(listen) > 95 || strings.ContainsAny(listen, "/\\") ||
		(listen != directoryName && !strings.HasPrefix(listen, directoryName+"-")) {
		return config, errors.New("定海麻将 listen 必须为 dhmj 或 dhmj-*")
	}
	if !validIdentity(config.RoomID) {
		return config, errors.New("定海麻将配置需要有效的 room_id")
	}
	node, err := model.ResolveNodeConfig(config.Node, path, listen)
	if err != nil {
		return config, err
	}
	if node.Nodes["online"] == "" || node.Nodes["settlement"] == "" {
		return config, errors.New("定海麻将需要配置 online 与 settlement 节点")
	}
	if !config.Room.valid() || config.RedisKey == "" {
		return config, errors.New("定海麻将房间分值、手续费或 Redis key 无效")
	}
	config.Node = node
	return config, nil
}

func run() (result error) {
	path := flag.String("config", "", "节点 YAML 配置文件")
	flag.Parse()
	config, err := loadDhmjConfig(*path)
	if err != nil {
		return err
	}
	node := config.Node
	options, err := redis.ParseURL(config.RedisURL)
	if err != nil {
		return errors.New("定海麻将 redis_url 无效")
	}
	options.Protocol, options.DisableIdentity, options.ContextTimeoutEnabled = 2, true, true
	options.MaxRetries = -1
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = time.Second, time.Second, time.Second
	client := redis.NewClient(options)
	defer func() { result = errors.Join(result, client.Close()) }()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	journal := settlementJournal{client: client, key: config.RedisKey + ":" + node.Listen}
	process, err := gamenode.Open(node.LogDirectory, node.Listen)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, process.Close()) }()
	nodes := make(map[cluster.NodeID]string, len(node.Nodes))
	for name, address := range node.Nodes {
		nodes[cluster.NodeID(name)] = address
	}
	runContext, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	err = gsr.Run(runContext, gsr.Config{
		Logging: logging.Config{Directory: node.LogDirectory},
		Cluster: gsr.ClusterConfig{Nodes: nodes},
	}, &mainService{node: cluster.NodeID(node.Listen), roomID: config.RoomID, rules: config.Room, journal: journal, process: process, stop: stop})
	if cause := context.Cause(runContext); cause != nil && !errors.Is(cause, context.Canceled) {
		return errors.Join(err, cause)
	}
	return err
}
