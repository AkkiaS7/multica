// Pure helpers, kept outside the stores barrel so tests that stub the barrel
// keep working.
import type { ReplyAim } from "./stores/comment-draft-store";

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
