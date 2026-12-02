import assert from "node:assert/strict";
import { test } from "node:test";
import { create } from "@bufbuild/protobuf";
import type { DemoClient } from "./client.js";
import { EnterTableResponseSchema, MsgId } from "./gen/demo/v1/game_pb.js";
import { enterTable } from "./table.js";

// 两种确定的业务结果提示不同操作，且一次入桌请求只发送一次。
test("入桌提示区分原座消失和恢复原游戏", async () => {
  for (const [response, message] of [
    [create(EnterTableResponseSchema, { result: { case: "originalTableGone", value: {} } }), /原座位已消失/],
    [create(EnterTableResponseSchema, { result: { case: "resumeGame", value: "dhmj" } }), /dhmj.*恢复原游戏/],
  ] as const) {
    const requests: MsgId[] = [];
    const client = {
      async request(id: MsgId) {
        requests.push(id);
        return response;
      },
    } as unknown as DemoClient;

    await assert.rejects(enterTable(client, "mole", true), message);
    assert.deepEqual(requests, [MsgId.C2S_ENTER_TABLE]);
  }
});
