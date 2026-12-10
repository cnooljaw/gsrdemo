package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/mysqlclient"
	"github.com/cnooljaw/gsrdemo/common/gamenode"
	"github.com/cnooljaw/gsrdemo/common/model"
	onlinerpc "github.com/cnooljaw/gsrdemo/common/rpc/online"
	"github.com/go-sql-driver/mysql"
)

const accessRedisKey = "gsrdemo:test:access"
const accessGameClaimKey = "gsrdemo:test:online:game"

var testRoomIDs = map[string]string{"landlord": "1001", "dhmj": "2001", "mole": "3001"}

func accessReadyRoomInstance(t *testing.T, node cluster.NodeID, address, room string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		value, err := tryAccessProcessRPC(t, node, address, gamenode.RoomServiceName, gamenode.CheckRoomTargetCommand, room)
		if err == nil {
			if instance, _ := value.(string); instance != "" {
				return instance
			}
			t.Fatalf("房间预检未返回目标实例: %s %v", node, value)
		}
		if time.Now().After(deadline) {
			t.Fatalf("目标节点未通过预检: %s %v", node, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// accessNodeProcess 仅保存本用例的进程及启动参数；回收仍由 startAccessProcess 统一负责。
type accessNodeProcess struct {
	process                 *os.Process
	binary, config, address string
}

// readAccessDatabaseDSN 只提取验收需要的 DSN；节点的其他配置由对应节点自行解析。
func readAccessDatabaseDSN(path string) (string, error) {
	var config struct {
		DSN   string         `yaml:"mysql_dsn"`
		Other map[string]any `yaml:",inline"`
	}
	if err := model.ReadYAMLFile(path, &config); err != nil {
		return "", err
	}
	return config.DSN, nil
}

func accessLiveDatabase(t *testing.T, node, database string) (*sql.DB, string) {
	t.Helper()
	dsn, err := readAccessDatabaseDSN("../../configs/" + node + "-01.local.yaml")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mysql.ParseDSN(dsn)
	if err != nil || parsed.DBName != database || parsed.Net != "tcp" || parsed.Addr != "127.0.0.1:3306" {
		t.Fatal("integration requires dedicated local database " + database)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db, err := mysqlclient.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dsn
}

// TestAccessDatabaseDSNReadsNodeSettings 保护验收可以从包含节点专有配置的单文档中读取 DSN，同时拒绝重复键和多文档。
func TestAccessDatabaseDSNReadsNodeSettings(t *testing.T) {
	const dsn = "example@tcp(127.0.0.1:3306)/gsrdemo_settlement"
	for _, test := range []struct {
		name, content string
		valid         bool
	}{
		{"settlement", "instance: settlement-01\nmysql_dsn: " + dsn + "\nwrite_workers: 12\nread_workers: 2\nmysql_connections: 10\nmailbox_capacity: 64\n", true},
		{"login", "instance: login-01\nmysql_dsn: " + dsn + "\nredis_url: redis://localhost:6379\ntoken_ttl_seconds: 3600\n", true},
		{"duplicate", "mysql_dsn: " + dsn + "\nmysql_dsn: other\n", false},
		{"multiple_documents", "mysql_dsn: " + dsn + "\n---\nmysql_dsn: other\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "node.yaml")
			if err := os.WriteFile(path, []byte(test.content), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := readAccessDatabaseDSN(path)
			if (err == nil) != test.valid || test.valid && got != dsn {
				t.Fatalf("配置解析不符合预期: dsn=%q err=%v", got, err)
			}
		})
	}
}

func freeAccessAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	return address
}

func waitAccessProcessListenerClosed(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		connection, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = connection.Close()
		if time.Now().After(deadline) {
			t.Fatal("stopped process listener still exists: " + address)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startAccessProcess 只回收本用例创建的子进程；输出文件归测试临时目录。
func startAccessProcess(t *testing.T, binary string, arguments []string, address string) *os.Process {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "process.log")
	output, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(binary, arguments...)
	command.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			_ = command.Process.Signal(syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(8 * time.Second):
				_ = command.Process.Kill()
				<-done
				t.Error("integration process shutdown timed out")
			}
			_ = output.Close()
		})
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return command.Process
		}
		select {
		case err := <-done:
			done <- err
			contents, _ := os.ReadFile(logPath)
			t.Fatalf("process exited: %v %s", err, contents)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("integration process listener not ready")
	return nil
}

// TestAccessThreeClientsLiveMySQL 保护三个不同账号并发进入同组、共享目标且各完成三次入账，余额/版本与逐锤结果一致。
func TestAccessThreeClientsLiveMySQL(t *testing.T) {
	runAccessClientsLiveMySQL(t, 3, 1, "mole", dhmjOutageNone)
}

type accessDemoPlayer struct {
	id                 uint64
	username, password string
	command            *exec.Cmd
	output             bytes.Buffer
}

func runAccessClientsLiveMySQL(t *testing.T, playerCount, accessCount int, game string, outage dhmjOutageMode) {
	t.Helper()
	runAccessProcessFixture(t, playerCount, accessCount, game, outage, false)
}

func runAccessProcessFixture(t *testing.T, playerCount, accessCount int, game string, outage dhmjOutageMode, rolling bool) {
	t.Helper()
	if os.Getenv("GSRDEMO_ACCESS_PROCESSES") != "1" {
		t.Skip("build all nodes/typeclient and set GSRDEMO_ACCESS_PROCESSES=1 for dedicated local databases")
	}
	loginDB, loginDSN := accessLiveDatabase(t, "login", "gsrdemo_login")
	settlementDB, settlementDSN := accessLiveDatabase(t, "settlement", "gsrdemo_settlement")
	budget := 45 * time.Second
	if game == "landlord" || game == "dhmj" {
		// 牌桌验收可能经历重发、服务器动画、响应窗口或托管等待。
		budget = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	players := make([]accessDemoPlayer, playerCount)
	operationIDs := []string{}
	for index := range players {
		player := &players[index]
		suffix, err := connectionID()
		if err != nil {
			t.Fatal(err)
		}
		player.username, player.password = "access-e2e-"+suffix[:12], "demo-"+suffix
		hash := sha256.Sum256([]byte(player.password))
		result, err := loginDB.ExecContext(ctx, "INSERT INTO accounts (username, password_hash) VALUES (?, ?)", player.username, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		signedID, err := result.LastInsertId()
		if err != nil || signedID <= 0 {
			t.Fatalf("account ID: %v", err)
		}
		player.id = uint64(signedID)
		t.Cleanup(func() {
			if _, err := loginDB.Exec("DELETE FROM accounts WHERE user_id = ? AND username = ?", player.id, player.username); err != nil {
				t.Error(err)
			}
		})
		var count int
		if err := settlementDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM silver_balances WHERE user_id = ?", player.id).Scan(&count); err != nil || count != 0 {
			t.Fatalf("new account requires an unused test wallet, count=%d err=%v", count, err)
		}
		operationIDs = append(operationIDs, fmt.Sprintf("wallet-init-%d", player.id))
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		tx, err := settlementDB.BeginTx(cleanup, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer tx.Rollback()
		batches := map[string]bool{}
		for _, id := range operationIDs {
			var batchID string
			err := tx.QueryRowContext(cleanup, "SELECT origin_batch FROM settlement_operations WHERE operation_id = ?", id).Scan(&batchID)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				t.Error(err)
				return
			}
			batches[batchID] = true
			if _, err := tx.ExecContext(cleanup, "DELETE FROM settlement_operations WHERE operation_id = ?", id); err != nil {
				t.Error(err)
				return
			}
		}
		for id := range batches {
			if _, err := tx.ExecContext(cleanup, "DELETE FROM settlement_batches WHERE batch_id = ?", id); err != nil {
				t.Error(err)
				return
			}
		}
		for _, player := range players {
			if _, err := tx.ExecContext(cleanup, "DELETE FROM silver_balances WHERE user_id = ?", player.id); err != nil {
				t.Error(err)
				return
			}
		}
		if err := tx.Commit(); err != nil {
			t.Error(err)
		}
	})
	directory := t.TempDir()
	routes := make(map[string]string)
	nodeNames := []string{"login", "online", "settlement", game, "access-01"}
	if rolling {
		nodeNames = []string{"login", "online", "settlement", game + "-old", game + "-new", "access-01"}
	}
	rollingLandlord := rolling && game == "landlord"
	if rollingLandlord {
		nodeNames = append(nodeNames, landlordOtherNode)
	}
	if outage == dhmjOutageRejoin || outage == dhmjOutageRestart {
		nodeNames = append(nodeNames, "mole")
	}
	if accessCount == 2 {
		nodeNames = append(nodeNames, "access-02")
	}
	for _, node := range nodeNames {
		routes[node] = freeAccessAddress(t)
	}
	gateAddresses := []string{freeAccessAddress(t)}
	if accessCount == 2 {
		gateAddresses = append(gateAddresses, freeAccessAddress(t))
	}
	gateAddress, redisAddress := gateAddresses[0], freeAccessAddress(t)
	var roomAdminAddress string
	if rolling {
		roomAdminAddress = freeAccessAddress(t)
	}
	nodes := "nodes:\n"
	for _, node := range nodeNames {
		nodes += "  " + node + ": " + routes[node] + "\n"
	}
	if err := os.WriteFile(filepath.Join(directory, "nodes.yaml"), []byte(nodes), 0600); err != nil {
		t.Fatal(err)
	}
	redisBinary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Fatal("redis-server required for explicit process integration")
	}
	_, redisPort, _ := net.SplitHostPort(redisAddress)
	startAccessProcess(t, redisBinary, []string{"--bind", "127.0.0.1", "--port", redisPort, "--save", "", "--appendonly", "yes", "--appendfsync", "always", "--dir", t.TempDir()}, redisAddress)
	processes := make(map[string]accessNodeProcess)
	for _, node := range nodeNames {
		role, gate := node, gateAddress
		if strings.HasPrefix(node, "access-") {
			role = "access"
		}
		if rolling && strings.HasPrefix(node, game+"-") {
			role = game
		}
		if node == "access-02" {
			gate = gateAddresses[1]
		}
		body := fmt.Sprintf("instance: %s\nlisten: %s\nnodes_file: nodes.yaml\nlog_directory: %s\n", node, node, strconv.Quote(filepath.Join(directory, "logs-"+node)))
		if node == "login" {
			body += "mysql_dsn: " + strconv.Quote(loginDSN) + "\nredis_url: redis://" + redisAddress + "/0\nredis_key: gsrdemo:test:auth\n"
		}
		if node == "online" {
			body += "redis_url: redis://" + redisAddress + "/0\nredis_key: " + accessGameClaimKey + "\n"
			body += fmt.Sprintf("default_rooms:\n  landlord: %q\n  dhmj: %q\n  mole: %q\n", testRoomIDs["landlord"], testRoomIDs["dhmj"], testRoomIDs["mole"])
			if roomAdminAddress != "" {
				body += fmt.Sprintf("room_admin:\n  address: %s\n  rooms:\n    - game: %s\n      room_id: %q\n      nodes: [%s-old, %s-new]\n",
					roomAdminAddress, game, testRoomIDs[game], game, game)
				if rollingLandlord {
					body += fmt.Sprintf("    - game: landlord\n      room_id: %q\n      nodes: [%s]\n", landlordOtherRoom, landlordOtherNode)
				}
			}
		}
		if node == "settlement" {
			body += "mysql_dsn: " + strconv.Quote(settlementDSN) + "\n"
		}
		room := testRoomIDs[role]
		if node == landlordOtherNode {
			room = landlordOtherRoom
		}
		if room != "" {
			body += fmt.Sprintf("redis_url: redis://%s/0\nredis_key: %s\nroom_id: %q\n", redisAddress, accessRedisKey, room)
		}
		if role == "access" {
			body += fmt.Sprintf("gate:\n  address: %s\n  max_connections: 8\n  max_frame_bytes: 4096\n  max_outbound_queue_bytes: 65536\n", gate)
		}
		path := filepath.Join(directory, node+".yaml")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		binary, err := filepath.Abs("../../bin/" + role)
		if err != nil {
			t.Fatal(err)
		}
		if node == "settlement" {
			for _, player := range players {
				command := exec.CommandContext(ctx, binary, "-config", path, "-init-wallet", strconv.FormatUint(player.id, 10), "-silver", "10000")
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("wallet initialization: %v %s", err, output)
				}
			}
		}
		if role == "mole" {
			command := exec.CommandContext(ctx, binary, "-config", path, "-init-accounting")
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("accounting initialization: %v %s", err, output)
			}
		}
		address := routes[node]
		if role == "access" {
			address = gate
		}
		process := startAccessProcess(t, binary, []string{"-config", path}, address)
		processes[node] = accessNodeProcess{process: process, binary: binary, config: path, address: address}
		if room != "" && !rolling {
			instance := accessReadyRoomInstance(t, cluster.NodeID(node), address, room)
			if revision := accessOnlineRPC(t, routes["online"], onlinerpc.SwitchReadyRoomNodeCommand, role, room, node, instance, uint64(0), "test"); revision != uint64(1) {
				t.Fatalf("默认房首次开房返回错误修订号: %v", revision)
			}
		}
	}
	if rollingLandlord {
		verifyLandlordRollingRoom(t, ctx, gateAddresses, players, settlementDB, &operationIDs, processes, redisAddress, roomAdminAddress)
		return
	}
	if rolling && game == "dhmj" {
		verifyDhmjRollingRoom(t, ctx, gateAddresses, players, settlementDB, &operationIDs, processes, redisAddress, roomAdminAddress)
		return
	}
	if rolling && game == "mole" {
		verifyMoleRollingRoom(t, ctx, gateAddresses, players, settlementDB, &operationIDs, processes, redisAddress, roomAdminAddress)
		return
	}
	if outage != dhmjOutageNone {
		verifyDhmjSettlementOutage(t, ctx, gateAddress, players, settlementDB, &operationIDs, processes["dhmj"], processes["settlement"], redisAddress, outage)
		return
	}
	clientPath, err := filepath.Abs("../../typeclient/dist/index.js")
	if err != nil {
		t.Fatal(err)
	}
	wrong := exec.CommandContext(ctx, "node", clientPath, "--url", "ws://"+gateAddress+"/ws", "--username", players[0].username, "--hits", "1")
	wrong.Stdin = strings.NewReader("wrong\n")
	if output, err := wrong.CombinedOutput(); err == nil || bytes.Contains(output, []byte(`"event":"enter"`)) {
		t.Fatalf("wrong credentials accepted: %v %s", err, output)
	}
	// 全部 Start 后再 Wait，确保是并发客户端，而不是逐个跑完的单客户端样本。
	for index := range players {
		player := &players[index]
		player.command = exec.CommandContext(ctx, "node", clientPath, "--url", "ws://"+gateAddresses[index%accessCount]+"/ws", "--username", player.username, "--hits", "3", "--game", game)
		player.command.Stdin = strings.NewReader(player.password + "\n")
		player.command.Stdout, player.command.Stderr = &player.output, &player.output
		if err := player.command.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// 后续客户端启动失败时，也回收此前已启动但尚未 Wait 的进程。
			if player.command.ProcessState == nil {
				_ = player.command.Process.Kill()
				_ = player.command.Wait()
			}
		})
	}
	// 先等待所有客户端退出，再解析/断言，避免失败时尚有客户端在写账务。
	clientErrors := make([]error, len(players))
	for index := range players {
		clientErrors[index] = players[index].command.Wait()
	}
	if game == "landlord" {
		verifyLandlordCLI(t, ctx, players, clientErrors, settlementDB, &operationIDs)
		verifyLandlordRecovery(t, ctx, gateAddresses, players, settlementDB, &operationIDs, processes["landlord"], processes["settlement"], redisAddress)
		return
	}
	if game == "dhmj" {
		verifyDhmjCLI(t, ctx, players, clientErrors, settlementDB, &operationIDs)
		return
	}
	group := ""
	sawThreeMembers, totalMisses := false, 0
	seenHits := map[string]bool{}
	for index := range players {
		player := &players[index]
		hitCount := 0
		playerHitIDs := []string{}
		var debit, credit int64
		playerGroup := ""
		for _, line := range bytes.Split(player.output.Bytes(), []byte{'\n'}) {
			var event struct {
				Event string          `json:"event"`
				Value json.RawMessage `json:"value"`
			}
			if json.Unmarshal(line, &event) != nil {
				continue
			}
			switch event.Event {
			case "enter":
				var value struct {
					Snapshot struct {
						TableId string            `json:"tableId"`
						Members []json.RawMessage `json:"members"`
					} `json:"snapshot"`
				}
				if err := json.Unmarshal(event.Value, &value); err != nil {
					t.Fatal(err)
				}
				playerGroup = value.Snapshot.TableId
				sawThreeMembers = sawThreeMembers || len(value.Snapshot.Members) == 3
			case "snapshot":
				var value struct {
					Members []json.RawMessage `json:"members"`
				}
				if err := json.Unmarshal(event.Value, &value); err != nil {
					t.Fatal(err)
				}
				sawThreeMembers = sawThreeMembers || len(value.Members) == 3
			case "miss":
				totalMisses++
			case "hit":
				var value struct {
					Hit struct {
						ID     string `json:"hitId"`
						Status string `json:"status"`
						Debit  string `json:"debit"`
						Credit string `json:"credit"`
					} `json:"hit"`
				}
				if err := json.Unmarshal(event.Value, &value); err != nil {
					t.Fatal(err)
				}
				if value.Hit.ID == "" || seenHits[value.Hit.ID] || value.Hit.Status != "accepted" {
					t.Fatalf("invalid/duplicate hit: %s", event.Value)
				}
				seenHits[value.Hit.ID] = true
				playerHitIDs = append(playerHitIDs, value.Hit.ID)
				operationIDs = append(operationIDs, value.Hit.ID)
				debitValue, err := strconv.ParseInt(value.Hit.Debit, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				creditValue, err := strconv.ParseInt(value.Hit.Credit, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				debit += debitValue
				credit += creditValue
				hitCount++
			case "settlement":
				t.Fatal("地鼠 CLI 不应再逐锤查询或输出入账回执")
			}
		}
		if clientErrors[index] != nil {
			t.Errorf("client %d: %v %s", index+1, clientErrors[index], player.output.Bytes())
		}
		if hitCount != 3 {
			t.Fatalf("client %d incomplete: hits=%d %s", index+1, hitCount, player.output.Bytes())
		}
		if playerGroup == "" || (group != "" && group != playerGroup) {
			t.Errorf("clients did not share a group: %q %q", group, playerGroup)
		}
		group = playerGroup
		accessWaitCommitted(t, ctx, settlementDB, playerHitIDs...)
		var amount int64
		var version uint64
		if err := settlementDB.QueryRowContext(ctx, "SELECT amount, version FROM silver_balances WHERE user_id = ?", player.id).Scan(&amount, &version); err != nil {
			t.Fatal(err)
		}
		if amount != 10000-debit+credit || version != 4 {
			t.Errorf("client %d wallet amount=%d version=%d debit=%d credit=%d", index+1, amount, version, debit, credit)
		}
		t.Logf("客户端 %d：%d 命中 / %d 入账，扣 %d 返 %d，余额 %d，版本 %d", index+1, hitCount, len(playerHitIDs), debit, credit, amount, version)
	}
	if playerCount == 3 && !sawThreeMembers {
		t.Error("no snapshot showed all three members")
	}
	t.Logf("%d 个接入节点，%d 个并发 CLI，共 %d 个唯一 HitID、%d 次目标失效后继续", accessCount, playerCount, len(seenHits), totalMisses)
	if accessCount == 2 {
		for _, player := range players {
			waitAccessMoleClaimReleased(t, ctx, redisAddress, player.id)
		}
		hitID := verifyAccessReconnect(t, ctx, routes, gateAddresses, &players[0], settlementDB, &operationIDs)
		verifyAccessProcessCrash(t, ctx, routes, gateAddresses, players[:2], settlementDB, &operationIDs, processes["access-01"].process, hitID)
		for _, player := range players[:2] {
			waitAccessMoleClaimReleased(t, ctx, redisAddress, player.id)
		}
		verifyAccessSettlementRecovery(t, ctx, gateAddresses[1], &players[0], settlementDB, &operationIDs,
			processes["settlement"], processes["mole"], redisAddress)
		verifyAccessSettlementRejection(t, ctx, gateAddresses[1], &players[2], &players[1], settlementDB,
			&operationIDs, routes["settlement"], redisAddress)
		verifyAccessOnlineUnavailable(t, ctx, processes["online"], gateAddresses[1], redisAddress, players[:2], settlementDB, &operationIDs)
	}
}
