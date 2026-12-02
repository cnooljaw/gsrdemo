import { create, toBinary } from "@bufbuild/protobuf";
import type { DemoClient } from "./client.js";
import {
  ActionAckSchema, EnterTableRequestSchema, EnterTableResponseSchema, GetTableSnapshotRequestSchema,
  GetTableSnapshotResponseSchema, LeaveTableRequestSchema, MsgId, ReadyTableRequestSchema,
} from "./gen/demo/v1/game_pb.js";

export async function enterTable(client: DemoClient, game: string, resumeOnly = false, roomId = "") {
  const response = await client.request(MsgId.C2S_ENTER_TABLE,
    toBinary(EnterTableRequestSchema, create(EnterTableRequestSchema, { game, resumeOnly, roomId: resumeOnly ? "" : roomId })),
    MsgId.S2C_ENTER_TABLE, EnterTableResponseSchema);
  switch (response.result.case) {
    case "snapshot":
      return response.result.value;
    case "resumeGame":
      throw new Error(`账号仍在 ${response.result.value}，请先恢复原游戏`);
    case "originalTableGone":
      throw new Error("原座位已消失，请重新选择游戏");
    default:
      throw new Error("入桌回包缺少结果");
  }
}

export async function getTableSnapshot(client: DemoClient) {
  const response = await client.request(MsgId.C2S_GET_TABLE_SNAPSHOT,
    toBinary(GetTableSnapshotRequestSchema, create(GetTableSnapshotRequestSchema)), MsgId.S2C_GET_TABLE_SNAPSHOT, GetTableSnapshotResponseSchema);
  return response.snapshot;
}

export function readyTable(client: DemoClient) {
  return client.request(MsgId.C2S_READY_TABLE,
    toBinary(ReadyTableRequestSchema, create(ReadyTableRequestSchema)), MsgId.S2C_ACTION_ACK, ActionAckSchema);
}

export function leaveTable(client: DemoClient) {
  return client.request(MsgId.C2S_LEAVE_TABLE,
    toBinary(LeaveTableRequestSchema, create(LeaveTableRequestSchema)), MsgId.S2C_ACTION_ACK, ActionAckSchema);
}
