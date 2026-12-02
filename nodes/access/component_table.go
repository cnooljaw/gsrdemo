package main

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/table"
)

type tableEntryRPC struct {
	node                           cluster.NodeID
	directory                      cluster.ServiceName
	resolve, resume, discard, join runtime.CommandID
	retryCode                      runtime.ErrorCode // 牌桌确认原座已经回收，可以重新 Resolve。
}

type tableRoute struct {
	id      table.ID
	service cluster.ServiceName
}

// joinNamedTable 返回应保留的路由。Join 已执行或结果未知时，断线清理仍需要该地址。
func joinNamedTable(self gsr.CommandContext, deps componentDependencies, identity agentIdentity, rpc tableEntryRPC, entry gameEntry) (tableRoute, any, error) {
	command := rpc.resolve
	args := []any{identity.UserID, identity.LoginID}
	if entry.resumeOnly {
		command, args = rpc.resume, append(args, entry.claimID)
	}
	for attempt := 0; attempt < 2; attempt++ {
		value, err := deps.Call(self, rpc.node, rpc.directory, command, args...)
		if err != nil {
			return tableRoute{}, nil, enterFailure(err)
		}
		fields, _ := value.(map[string]any)
		id, _ := fields["table_id"].(string)
		service, _ := fields["service_name"].(string)
		membership, _ := fields["membership"].(string)
		if id == "" || service == "" || membership == "" {
			return tableRoute{}, nil, errInvalidBackendReply
		}
		route := tableRoute{id: table.ID(id), service: cluster.ServiceName(service)}
		snapshot, err := deps.Call(self, rpc.node, route.service, rpc.join,
			identity.UserID, identity.LoginID, string(identity.AccessNode), string(identity.AgentName), membership, entry.claimID, entry.resumeOnly)
		if err == nil {
			return route, snapshot, nil
		}
		// 只有明确桌已消失才清理其路由。再次请求仍遵守进入或原桌恢复的模式。
		if errors.Is(err, runtime.ErrServiceNotFound) || errors.Is(err, runtime.ErrServiceClosed) || errors.Is(err, runtime.ErrServicePanicked) {
			if _, discardErr := deps.Call(self, rpc.node, rpc.directory, rpc.discard, id); discardErr != nil {
				return tableRoute{}, nil, discardErr
			}
			continue
		}
		var status *runtime.StatusError
		if !entry.resumeOnly && rpc.retryCode != "" && errors.As(err, &status) && status.Code == rpc.retryCode {
			continue
		}
		if enterOutcomeUnknown(err) {
			return route, nil, &unknownEnterError{err}
		}
		return tableRoute{}, nil, err
	}
	return tableRoute{}, nil, runtime.ErrServiceNotFound
}

// leaveTableResult 只在后端确认或原服务明确不存在时允许清掉本连接的桌路由。
func leaveTableResult(value any, err error) error {
	if errors.Is(err, runtime.ErrServiceNotFound) {
		return nil
	}
	return actionResult(value, err)
}
