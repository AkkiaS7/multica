import { describe, expect, it } from "vitest";
import { isReplyDraftTargetMissing, replyDraftRouting } from "./reply-draft-routing";

const DELETED = "2026-12-20T00:00:00Z";
const thread = (rootDeleted = false, replyDeleted = false) => ({
  entry: { id: "root", deleted_at: rootDeleted ? DELETED : null },
  replies: [{ id: "child", deleted_at: replyDeleted ? DELETED : null }],
});

describe("isReplyDraftTargetMissing", () => {
  const aimRoot = replyDraftRouting({ replyAim: { commentId: "root", actorName: "Lambda" } }, "root");
  const quoteRoot = replyDraftRouting({ replyTarget: { commentId: "root" } }, "root");
  const aimChild = replyDraftRouting({ replyAim: { commentId: "child", actorName: "Lambda" } }, "root");
  const quoteChild = replyDraftRouting({ replyTarget: { commentId: "child" } }, "root");
  const plain = replyDraftRouting(undefined, "root");

  it("judges a Reply aim and a quote of the root alike once the root is deleted", () => {
    expect(aimRoot.aimed).toBe(true);
    expect(quoteRoot.aimed).toBe(false);
    expect(isReplyDraftTargetMissing(aimRoot, thread())).toBe(false);
    expect(isReplyDraftTargetMissing(quoteRoot, thread())).toBe(false);
    // Deleted while a "Stop and send" was waiting on the server.
    expect(isReplyDraftTargetMissing(aimRoot, thread(true))).toBe(true);
    expect(isReplyDraftTargetMissing(quoteRoot, thread(true))).toBe(true);
  });

  it("judges a Reply aim and a quote of a reply alike once it is tombstoned or removed", () => {
    for (const routing of [aimChild, quoteChild]) {
      expect(isReplyDraftTargetMissing(routing, thread())).toBe(false);
      expect(isReplyDraftTargetMissing(routing, thread(false, true))).toBe(true);
      expect(isReplyDraftTargetMissing(routing, { entry: { id: "root" }, replies: [] })).toBe(true);
    }
  });

  it("never blocks a plain thread reply, even under a deleted root", () => {
    expect(plain.replySource).toBe("thread_input");
    expect(isReplyDraftTargetMissing(plain, thread(true))).toBe(false);
  });
});
