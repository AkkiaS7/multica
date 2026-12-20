// Pure helpers, kept outside the stores barrel so tests that stub the barrel
// keep working.
import type { ReplyAim } from "./stores/comment-draft-store";
import { isDeletedComment } from "./comment-deletion";

/**
 * Where a thread reply draft goes. The one reading of a reply draft: the
 * composer previews it and the send uses it, so the two can never disagree. A quoted selection's target wins over a Reply-action aim;
 * with neither, the reply is a `thread_input` reply to the thread root.
 */
export interface ReplyDraftRouting {
  parentId: string;
  replySource?: "thread_input";
  onlyAgentIds?: string[];
  /** The comment the author chose (quote or Reply action), if any. */
  chosenId?: string;
  /** Whether that choice is a Reply-action aim (vs a quoted selection). */
  aimed: boolean;
}

export function replyDraftRouting(draft: { replyTarget?: { commentId: string }; replyAim?: ReplyAim; replyOnlyAgentIds?: string[] } | undefined, rootId: string): ReplyDraftRouting {
  const chosenId = draft?.replyTarget?.commentId ?? draft?.replyAim?.commentId;
  return {
    parentId: chosenId ?? rootId,
    replySource: chosenId ? undefined : "thread_input",
    onlyAgentIds: draft?.replyOnlyAgentIds?.length ? draft.replyOnlyAgentIds : undefined,
    chosenId,
    aimed: !draft?.replyTarget && !!draft?.replyAim,
  };
}

export function sameReplyDraftRouting(a: ReplyDraftRouting, b: ReplyDraftRouting): boolean {
  return a.parentId === b.parentId && a.replySource === b.replySource && a.aimed === b.aimed
    && (a.onlyAgentIds ?? []).join(",") === (b.onlyAgentIds ?? []).join(",");
}

type ThreadComment = { id: string; deleted_at?: string | null };

/**
 * Whether the comment the author explicitly chose (quote or Reply action) is
 * gone from the thread. Both kinds of choice are judged alike: a deleted
 * root's tombstone no longer speaks for its author, and a reply that was
 * removed or tombstoned is as gone as one never loaded. A plain thread reply
 * (nothing chosen) is never missing — it still posts under a deleted root.
 */
export function isReplyDraftTargetMissing(
  routing: Pick<ReplyDraftRouting, "chosenId">,
  thread: { entry: ThreadComment; replies: readonly ThreadComment[] },
): boolean {
  const id = routing.chosenId;
  if (!id) return false;
  if (id === thread.entry.id) return isDeletedComment(thread.entry);
  return !thread.replies.some((r) => r.id === id && !isDeletedComment(r));
}
