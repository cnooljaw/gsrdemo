package main

import (
	"testing"
	"time"

	commonv1 "github.com/cnooljaw/gsr/protocol/gen/go/gsr/common/v1"
	demopb "github.com/cnooljaw/gsrdemo/nodes/access/gen/demo/v1"
	"google.golang.org/protobuf/proto"
)

func accessAuthenticate(t *testing.T, client *accessClient, username, password string) *demopb.PasswordAuthResponse {
	t.Helper()
	var result demopb.PasswordAuthResponse
	accessProcessResponse(t, client, demopb.MsgId_C2S_PASSWORD_AUTH, demopb.MsgId_S2C_PASSWORD_AUTH, &demopb.PasswordAuthRequest{Username: username, Password: password}, &result)
	return &result
}
func accessLogin(t *testing.T, client *accessClient, username, password string) *commonv1.Envelope {
	t.Helper()
	envelope := accessRequest(t, client, demopb.MsgId_C2S_PASSWORD_AUTH, &demopb.PasswordAuthRequest{Username: username, Password: password})
	if envelope.MsgId != uint32(demopb.MsgId_S2C_PASSWORD_AUTH) {
		return envelope
	}
	var auth demopb.PasswordAuthResponse
	if err := proto.Unmarshal(envelope.Payload, &auth); err != nil {
		t.Fatal(err)
	}
	return accessRequest(t, client, demopb.MsgId_C2S_LOGIN, &demopb.LoginRequest{AccessToken: auth.AccessToken})
}
func accessLoginResponse(t *testing.T, client *accessClient, username, password string, result *demopb.LoginResponse) {
	t.Helper()
	envelope := accessLogin(t, client, username, password)
	if envelope.MsgId != uint32(demopb.MsgId_S2C_LOGIN) {
		t.Fatal("Token 登录失败", envelope.MsgId)
	}
	if err := proto.Unmarshal(envelope.Payload, result); err != nil {
		t.Fatal(err)
	}
}

// TestAccessAuthenticationIsNotLogin 保护密码认证不绑定 Online、不开放游戏，Token 登录才建立会话。
func TestAccessAuthenticationIsNotLogin(t *testing.T) {
	address, backend, _ := startAccessBusiness(t)
	client := dialAccess(t, address)
	auth := accessAuthenticate(t, client, "alice", "password")
	if auth.AccessToken == "" || auth.UserId != 7 {
		t.Fatal("缺少认证凭据")
	}
	if current := accessFixtureRPC(t, backend, 99); current != nil {
		t.Fatal("认证提前绑定 Online")
	}
	if response := accessRequest(t, client, demopb.MsgId_C2S_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}); response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatal("认证后未登录即可进入游戏")
	}
	accessProcessResponse(t, client, demopb.MsgId_C2S_LOGIN, demopb.MsgId_S2C_LOGIN, &demopb.LoginRequest{AccessToken: auth.AccessToken}, &demopb.LoginResponse{})
	if current := accessFixtureRPC(t, backend, 99); current == nil {
		t.Fatal("Token 登录未绑定")
	}
}

// TestAccessAuthFailureClosesOnlyFailedConnection 保护错误密码/无效 Token 返回错误并关闭当前连接，旧在线用户仍可游戏。
func TestAccessAuthFailureClosesOnlyFailedConnection(t *testing.T) {
	address, backend, _ := startAccessBusiness(t)
	healthy := dialAccess(t, address)
	accessLoginResponse(t, healthy, "alice", "password", &demopb.LoginResponse{})
	before := accessFixtureRPC(t, backend, 99).(map[string]any)
	for _, tokenFailure := range []bool{false, true} {
		failed := dialAccess(t, address)
		var response *commonv1.Envelope
		if tokenFailure {
			response = accessRequest(t, failed, demopb.MsgId_C2S_LOGIN, &demopb.LoginRequest{AccessToken: "bad"})
		} else {
			response = accessRequest(t, failed, demopb.MsgId_C2S_PASSWORD_AUTH, &demopb.PasswordAuthRequest{Username: "alice", Password: "wrong"})
		}
		if response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
			t.Fatal("未收到认证错误")
		}
		accessExpectNoMoreMessages(t, failed)
		if current := accessFixtureRPC(t, backend, 99).(map[string]any); current["login_id"] != before["login_id"] {
			t.Fatal("失败连接影响旧登录")
		}
	}
	accessProcessResponse(t, healthy, demopb.MsgId_C2S_ENTER_TABLE, demopb.MsgId_S2C_ENTER_TABLE, &demopb.EnterTableRequest{Game: "mole"}, &demopb.EnterTableResponse{})
}

// TestAccessUnknownBindCleansCandidate 保护 Bind 已替换但结果未知时关闭失败连接、清理候选身份，后续显式登录可重建目录。
func TestAccessUnknownBindCleansCandidate(t *testing.T) {
	address, backend, _ := startAccessBusiness(t, "bind-result-unknown")
	old := dialAccess(t, address)
	accessLoginResponse(t, old, "alice", "password", &demopb.LoginResponse{})
	previous := accessFixtureRPC(t, backend, 99).(map[string]any)

	failed := dialAccess(t, address)
	response := accessLogin(t, failed, "alice", "password")
	if response.MsgId != uint32(commonv1.MsgId_S2C_ERROR_RESPONSE) {
		t.Fatal("Bind 结果未知却返回登录成功", response)
	}
	accessExpectNoMoreMessages(t, failed)
	deadline := time.Now().Add(time.Second)
	for current := accessFixtureRPC(t, backend, 99); current != nil; current = accessFixtureRPC(t, backend, 99) {
		if current.(map[string]any)["login_id"] == previous["login_id"] {
			t.Fatal("恢复了旧绑定，掩盖了已执行的替换")
		}
		if time.Now().After(deadline) {
			t.Fatal("未按候选 LoginID 清理已生效的绑定", current)
		}
		time.Sleep(10 * time.Millisecond)
	}

	rebuilt := dialAccess(t, address)
	accessLoginResponse(t, rebuilt, "alice", "password", &demopb.LoginResponse{})
	current := accessFixtureRPC(t, backend, 99).(map[string]any)
	if current["login_id"] == previous["login_id"] {
		t.Fatal("显式重登复用了旧身份")
	}
}

// TestAccessLoginReturnsResumeGame 保护新连接收到确切的原游戏提示；占用不可读不会误把登录当作失败。
func TestAccessLoginReturnsResumeGame(t *testing.T) {
	for _, test := range []struct{ scenario, want string }{
		{"login-resume-game", "landlord"},
		{"login-game-unavailable", ""},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			address, _, _ := startAccessBusiness(t, test.scenario)
			old := dialAccess(t, address)
			accessLoginResponse(t, old, "alice", "password", &demopb.LoginResponse{})
			current := dialAccess(t, address)
			var result demopb.LoginResponse
			accessLoginResponse(t, current, "alice", "password", &result)
			if result.GetUserId() != 7 || result.GetResumeGame() != test.want {
				t.Fatalf("登录结果 = %v，期望原游戏 %q", &result, test.want)
			}
			accessExpectNoMoreMessages(t, old)
		})
	}
}
