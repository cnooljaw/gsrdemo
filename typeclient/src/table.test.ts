import assert from "node:assert/strict";
import { test } from "node:test";
import { create, fromBinary } from "@bufbuild/protobuf";
import type { DemoClient } from "./client.js";
import { EnterTableRequestSchema, EnterTableResponseSchema, MsgId } from "./gen/demo/v1/game_pb.js";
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

// 恢复从原占用取房间，普通入桌发送用户选择的房间。
test("三款游戏选房和恢复使用各自的入桌参数", async () => {
  for (const game of ["mole", "landlord", "dhmj"]) {
    for (const resumeOnly of [false, true]) {
      const client = {
        async request(id: MsgId, payload: Uint8Array) {
          assert.equal(id, MsgId.C2S_ENTER_TABLE);
          const request = fromBinary(EnterTableRequestSchema, payload);
          assert.equal(request.game, game);
          assert.equal(request.resumeOnly, resumeOnly);
          assert.equal(request.roomId, resumeOnly ? "" : "1001");
          return create(EnterTableResponseSchema, { result: { case: "snapshot", value: { roomId: resumeOnly ? "2002" : "1001" } } });
        },
      } as unknown as DemoClient;
      const snapshot = await enterTable(client, game, resumeOnly, "1001");
      assert.equal(snapshot.roomId, resumeOnly ? "2002" : "1001");
    }
  }
});
