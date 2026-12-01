package main

import (
	"errors"

	"github.com/cnooljaw/gsr"
	"github.com/cnooljaw/gsr/cluster"
	"github.com/cnooljaw/gsr/runtime"
	"github.com/cnooljaw/gsrdemo/common/table"
)

type tableEntryRPC struct {
	node                   cluster.NodeID
	directory              cluster.ServiceName
	resolve, discard, join runtime.CommandID
	retryCode              runtime.ErrorCode // 牌桌确认原座已经回收，可以重新 Resolve。
}

type tableRoute struct {
	id      table.ID
	service cluster.ServiceName
}

// joinNamedTable 返回应保留的路由。Join 已执行或结果未知时，断线清理仍需要该地址。
func joinNamedTable(self gsr.CommandContext, deps componentDependencies, identity agentIdentity, rpc tableEntryRPC) (tableRoute, any, error) {
	for attempt := 0; attempt < 2; attempt++ {
		value, err := deps.Call(self, rpc.node, rpc.directory, rpc.resolve, identity.UserID, identity.LoginID)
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
			identity.UserID, identity.LoginID, string(identity.AccessNode), string(identity.AgentName), membership)
		if err == nil {
			return route, snapshot, nil
		}
		// 只有明确桌已消失才清理整张桌的路由。单个座位过期只需重新选桌。
		if errors.Is(err, runtime.ErrServiceNotFound) || errors.Is(err, runtime.ErrServiceClosed) || errors.Is(err, runtime.ErrServicePanicked) {
			if _, discardErr := deps.Call(self, rpc.node, rpc.directory, rpc.discard, id); discardErr != nil {
				return tableRoute{}, nil, discardErr
			}
			continue
		}
		var status *runtime.StatusError
		if rpc.retryCode != "" && errors.As(err, &status) && status.Code == rpc.retryCode {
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
