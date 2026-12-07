package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/logging"
	"github.com/cnooljaw/gsrdemo/common/model"
	"github.com/redis/go-redis/v9"
)

type onlineConfig struct {
	Node         model.NodeConfig  `yaml:",inline"`
	RedisURL     string            `yaml:"redis_url"`
	RedisKey     string            `yaml:"redis_key"`
	DefaultRooms map[string]string `yaml:"default_rooms"`
	RoomAdmin    roomAdminConfig   `yaml:"room_admin"`
}

func (config onlineConfig) validateRooms(nodes map[string]string) error {
	if err := config.RoomAdmin.validate(nodes); err != nil {
		return err
	}
	owners := make(map[string]string, len(config.RoomAdmin.Rooms)+len(config.DefaultRooms))
	for _, room := range config.RoomAdmin.Rooms {
		owners[room.ID] = room.Game
	}
	for game, room := range config.DefaultRooms {
		if !validOnlineIdentifier(game) || !validOnlineIdentifier(room) {
			return fmt.Errorf("无效的默认房间配置: %q → %q", game, room)
		}
		if owner := owners[room]; owner != "" && owner != game {
			return fmt.Errorf("房号 %q 同时属于 %q 和 %q", room, owner, game)
		}
		owners[room] = game
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (result error) {
	path := flag.String("config", "", "节点 YAML 配置文件")
	flag.Parse()
	if *path == "" {
		return errors.New("config path is required")
	}
	var config onlineConfig
	if err := model.ReadYAMLFile(*path, &config); err != nil {
		return err
	}
	node, err := model.ResolveNodeConfig(config.Node, *path, "online")
	if err != nil {
		return err
	}
	if err := config.validateRooms(node.Nodes); err != nil {
		return err
	}
	if config.RedisURL == "" {
		config.RedisURL = "redis://127.0.0.1:6379/0"
	}
	if config.RedisKey == "" {
		config.RedisKey = "gsrdemo:online:game"
	}
	if !validOnlineIdentifier(config.RedisKey) {
		return errors.New("invalid redis_key")
	}
	options, err := redis.ParseURL(config.RedisURL)
	if err != nil {
		return errors.New("invalid redis_url")
	}
	options.Protocol, options.DisableIdentity, options.ContextTimeoutEnabled = 2, true, true
	options.MaxRetries = -1
	options.DialerRetries = 1
	options.DialTimeout, options.ReadTimeout, options.WriteTimeout = gameStoreTimeout, gameStoreTimeout, gameStoreTimeout
	client := redis.NewClient(options)
	defer func() { result = errors.Join(result, client.Close()) }()
	claims := gameClaimStore{client: client, prefix: config.RedisKey}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	nodes := make(map[cluster.NodeID]string, len(node.Nodes))
	for name, address := range node.Nodes {
		nodes[cluster.NodeID(name)] = address
	}
	return gsr.Run(ctx, gsr.Config{
		Logging: logging.Config{Directory: node.LogDirectory},
		Cluster: gsr.ClusterConfig{Nodes: nodes},
	}, NewMain(cluster.NodeID(node.Listen), claims, config.DefaultRooms, config.RoomAdmin))
}
