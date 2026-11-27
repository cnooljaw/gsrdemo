import { create, toBinary } from "@bufbuild/protobuf";
import type { DemoClient } from "./client.js";
import { DhmjScene, dhmjView, type DhmjView } from "./dhmj_state.js";
import {
  ActionAckSchema, DhmjDiscardRequestSchema, EnterTableRequestSchema, EnterTableResponseSchema,
  LeaveTableRequestSchema, DhmjPassSelfRequestSchema, ReadyTableRequestSchema, DhmjRespondRequestSchema,
  DhmjSelfWinRequestSchema, GetTableSnapshotRequestSchema, GetTableSnapshotResponseSchema, MsgId,
} from "./gen/demo/v1/game_pb.js";

const claimHu = 6n;
const pass = 7n;

function chooseAction(view: DhmjView): { key: string; id: MsgId; payload: Uint8Array } | undefined {
  if (view.trustees[Number(view.seat)]) return;
  if (view.operationPhase === "respond" && view.offers.length !== 0) {
    const action = view.offers.includes(claimHu) ? claimHu : pass;
    return { key: `window:${view.windowId}`, id: MsgId.C2S_DHMJ_RESPOND,
      payload: toBinary(DhmjRespondRequestSchema, create(DhmjRespondRequestSchema, { windowId: view.windowId, action })) };
  }
  if (view.operationPhase === "self" && view.canSelfWin) {
    return { key: `turn:${view.turn}`, id: MsgId.C2S_DHMJ_SELF_WIN,
      payload: toBinary(DhmjSelfWinRequestSchema, create(DhmjSelfWinRequestSchema, { turn: view.turn })) };
  }
  if (view.operationPhase === "self" && view.selfAction) {
    return { key: `turn:${view.turn}`, id: MsgId.C2S_DHMJ_PASS_SELF,
      payload: toBinary(DhmjPassSelfRequestSchema, create(DhmjPassSelfRequestSchema, { turn: view.turn })) };
  }
  const tile = view.canDiscard ? view.hand.find(tile => tile > 0n && tile < 0x41n) : undefined;
  if (tile !== undefined) {
    return { key: `turn:${view.turn}`, id: MsgId.C2S_DHMJ_DISCARD,
      payload: toBinary(DhmjDiscardRequestSchema, create(DhmjDiscardRequestSchema, { turn: view.turn, tile })) };
  }
}

export async function runDhmj(client: DemoClient, print: (event: string, value: unknown) => void): Promise<void> {
  const scene = new DhmjScene(print);
  client.onDhmjPush = event => scene.accept(event);
  try {
    const entry = await client.request(MsgId.C2S_ENTER_TABLE,
      toBinary(EnterTableRequestSchema, create(EnterTableRequestSchema, { game: "dhmj" })), MsgId.S2C_ENTER_TABLE, EnterTableResponseSchema);
    const entered = dhmjView(entry.snapshot);
    print("dhmj_enter", entered);
    scene.restore(entered);

    const recover = async () => {
      const reply = await client.request(MsgId.C2S_GET_TABLE_SNAPSHOT,
        toBinary(GetTableSnapshotRequestSchema, create(GetTableSnapshotRequestSchema)), MsgId.S2C_GET_TABLE_SNAPSHOT, GetTableSnapshotResponseSchema);
      const view = dhmjView(reply.snapshot);
      print("dhmj_recover", { revision: view.revision, phase: view.phase });
      scene.restore(view);
    };
    const sendAction = (id: MsgId, payload: Uint8Array) => client.request(id, payload, MsgId.S2C_ACTION_ACK, ActionAckSchema);
    let readySent = false;
    let lastAction = "";
    for (;;) {
      client.closed.throwIfAborted();
      if (scene.needsSync) {
        await recover();
        continue;
      }
      const view = scene.view!;
      if (view.phase === "finished" && view.settlement?.status === "committed") {
        print("dhmj_settlement", view.settlement);
        break;
      }
      if (view.phase === "waiting" && !readySent && !view.players.find(p => p.seat === view.seat)?.ready) {
        readySent = true;
        try {
          await sendAction(MsgId.C2S_READY_TABLE, toBinary(ReadyTableRequestSchema, create(ReadyTableRequestSchema)));
        } catch (error) {
          await recover();
          const current = scene.view!;
          if (current.phase === "waiting" && !current.players.find(p => p.seat === current.seat)?.ready) throw error;
        }
        continue;
      }
      const action = chooseAction(view);
      if (action && action.key !== lastAction) {
        lastAction = action.key;
        const windowId = view.windowId;
        print("dhmj_action", { id: action.id, turn: view.turn, windowId });
        try {
          await sendAction(action.id, action.payload);
          if (action.id === MsgId.C2S_DHMJ_RESPOND) scene.acceptResponse(windowId);
        } catch {
          await recover();
        }
        continue;
      }
      if (!await scene.wait(client.closed)) await recover();
    }
    await sendAction(MsgId.C2S_LEAVE_TABLE, toBinary(LeaveTableRequestSchema, create(LeaveTableRequestSchema)));
    print("dhmj_leave", {});
  } finally {
    client.onDhmjPush = undefined;
  }
}
