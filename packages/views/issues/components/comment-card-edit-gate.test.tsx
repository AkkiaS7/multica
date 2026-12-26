import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { forwardRef, useEffect, useImperativeHandle, useRef, type ComponentProps, type ReactNode, type Ref } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { Attachment, TimelineEntry } from "@multica/core/types";
import type { UploadResult } from "@multica/core/hooks/use-file-upload";
import { useCommentDraftStore } from "@multica/core/issues/stores";
import { renderWithI18n } from "../../test/i18n";

const apiUploadFile = vi.hoisted(() => vi.fn());
const uploadWithToast = vi.hoisted(() => vi.fn());
const editorDefaultValues = vi.hoisted(() => ({
  values: [] as Array<string | undefined>,
}));

// The real handle mints an id when it inserts the placeholder and hands it to
// the uploader, which adopts it as the draft `clientUploadId`. Mocks must do
// the same or the two records drift apart only in tests.
let mockUploadIdSeq = 0;

vi.mock("@multica/core/permissions", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/permissions")>()),
  useIsGuest: () => false,
}));
vi.mock("@multica/core/api", () => ({
  // Uploads flow through the coordinator, which calls api.uploadFile (MUL-5181).
  api: { uploadFile: apiUploadFile },
  dispatchReasonCode: () => undefined,
  errorCode: (error: unknown) =>
    typeof error === "object" && error !== null && "body" in error
      ? (error as { body?: { code?: string } }).body?.code
      : undefined,
}));

// Lets a test hold "stop and start over" open while
// the author re-aims the reply. Without a hold it behaves like no runs to stop.
const stopRuns = vi.hoisted(() => ({ hold: null as null | Promise<boolean> }));
vi.mock("./use-stop-runs-before-send", () => ({
  useStopRunsBeforeSend: () => () => stopRuns.hold ?? Promise.resolve(true),
}));

vi.mock("../../navigation", () => ({
  useNavigation: () => ({
    push: vi.fn(),
    pathname: "/acme/issues",
    getShareableUrl: (p: string) => `https://app.example${p}`,
  }),
}));

vi.mock("@multica/core/workspace/hooks", () => ({
  useActorName: () => ({ getActorName: () => "Ada" }),
}));

vi.mock("../../common/actor-avatar", () => ({
  ActorAvatar: () => null,
}));

// The trigger-preview chips have their own suite; inert here so this file
// stays about the edit gate.
vi.mock("../hooks/use-comment-trigger-preview", () => ({
  useCommentTriggerPreview: () => ({ agents: [], blocked: [] }),
}));

vi.mock("../../editor", async () => ({
  // Real submit gate (pure React) driven by the mock editor below.
  ...(await vi.importActual<typeof import("../../editor/use-upload-gate")>(
    "../../editor/use-upload-gate",
  )),
  // The card nests a ReplyInput, which is readonly-first — real controller.
  ...(await vi.importActual<typeof import("../../editor/use-lazy-editor")>(
    "../../editor/use-lazy-editor",
  )),
  // Real await-then-render submit contract (pure React) — the edit save path
  // now delegates to it.
  ...(await vi.importActual<typeof import("../../editor/use-composer-submit")>(
    "../../editor/use-composer-submit",
  )),
  useEditorUpload: () => ({ uploadWithToast, upload: vi.fn(), uploading: false }),
  useFileDropZone: () => ({ isDragOver: false, dropZoneProps: {} }),
  FileDropOverlay: () => null,
  ReadonlyContent: ({ content }: { content: string }) => <div>{content}</div>,
  Attachment: () => null,
  AttachmentDownloadProvider: ({ children }: { children: ReactNode }) => <>{children}</>,
  ContentEditor: forwardRef(function MockContentEditor(
    {
      defaultValue,
      onUpdate,
      onUploadFile,
      onUploadingChange,
      onSubmit,
      placeholder,
      ariaLabel,
    }: {
      defaultValue?: string;
      onUpdate?: (markdown: string) => void;
      onUploadFile?: (file: File, uploadId: string) => Promise<UploadResult | null>;
      onUploadingChange?: (uploading: boolean) => void;
      onSubmit?: () => void;
      placeholder?: string;
      ariaLabel?: string;
    },
    ref: Ref<unknown>,
  ) {
    editorDefaultValues.values.push(defaultValue);
    const valueRef = useRef(defaultValue ?? "");
    const textareaRef = useRef<HTMLTextAreaElement>(null);
    // Mirrors the real editor's `uploading` node attrs — see the sibling
    // composer suite for the same stand-in.
    const inFlightRef = useRef(0);
    // Mirrors the real editor publishing its current answer on subscribe: a
    // fresh instance owns no pending upload, so it reports "not uploading".
    useEffect(() => {
      onUploadingChange?.(inFlightRef.current > 0);
      // eslint-disable-next-line react-hooks/exhaustive-deps
    }, []);
    useImperativeHandle(ref, () => ({
      getMarkdown: () => valueRef.current,
      clearContent: () => { valueRef.current = ""; },
      focus: () => {},
      blur: () => {},
      uploadFile: async (file: File) => {
        inFlightRef.current += 1;
        if (inFlightRef.current === 1) onUploadingChange?.(true);
        try {
          const result = await onUploadFile?.(file, `mock-upload-${++mockUploadIdSeq}`);
          if (!result) return;
          valueRef.current = `${valueRef.current}\n${result.url}`.trim();
          onUpdate?.(valueRef.current);
        } finally {
          inFlightRef.current -= 1;
          if (inFlightRef.current === 0) onUploadingChange?.(false);
        }
      },
      hasActiveUploads: () => inFlightRef.current > 0,
      // Placeholder rebuild contract: the real handle draws a card for an
      // upload the document is not showing and reports whether it landed.
      // Mocks track ids only — no document to draw into.
      insertUploadPlaceholder: () => true,
      settleUploadPlaceholder: () => false,
      // The real handle applies content the `defaultValue` prop cannot land
      // (mount-only) and does so without emitting an update.
      adoptContent: (markdown: string) => {
        valueRef.current = markdown;
        if (textareaRef.current) textareaRef.current.value = markdown;
      },
    }));
    return (
      <textarea
        aria-label={ariaLabel}
        ref={textareaRef}
        data-testid="editor"
        defaultValue={defaultValue}
        placeholder={placeholder}
        onChange={(e) => {
          valueRef.current = e.target.value;
          onUpdate?.(e.target.value);
        }}
        onKeyDown={(e) => {
          if ((e.metaKey || e.ctrlKey) && e.key === "Enter") onSubmit?.();
        }}
      />
    );
  }),
}));

import { CommentCard } from "./comment-card";

const entry: TimelineEntry = {
  id: "comment-1",
  issue_id: "issue-1",
  parent_id: null,
  // `actor_*` is what the own-comment / can-edit rule reads.
  actor_type: "member",
  actor_id: "user-1",
  content: "Original body",
  type: "comment",
  created_at: "2026-07-01T00:00:00Z",
  updated_at: "2026-07-01T00:00:00Z",
  revision: 7,
  attachments: [],
  reactions: [],
} as unknown as TimelineEntry;

function renderCard(onEdit = vi.fn().mockResolvedValue(undefined), overrides: Partial<ComponentProps<typeof CommentCard>> = {}) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const onReply = vi.fn().mockResolvedValue(true);
  const onDelete = vi.fn();
  const onToggleReaction = vi.fn();
  const card = (props: Partial<ComponentProps<typeof CommentCard>> = {}) => (
    <QueryClientProvider client={qc}>
      <CommentCard
        issueId="issue-1"
        entry={entry}
        replies={[]}
        currentUserId="user-1"
        onReply={onReply}
        onEdit={onEdit}
        onDelete={onDelete}
        onToggleReaction={onToggleReaction}
        {...overrides}
        {...props}
      />
    </QueryClientProvider>
  );
  const view = renderWithI18n(card());
  return { ...view, onEdit, rerenderCard: (props: Partial<ComponentProps<typeof CommentCard>>) => view.rerender(card(props)) };
}

/** Open the row's ⋯ menu and click Edit. The trigger is icon-only with no
 *  accessible name, so it is addressed by its menu popup role. */
async function startEditing() {
  const trigger = document.querySelector('button[aria-haspopup="menu"]');
  if (!trigger) throw new Error("Expected the comment actions menu trigger");
  fireEvent.click(trigger);
  fireEvent.click(await screen.findByText("Edit"));
  await screen.findByTestId("editor");
}

function getSaveButton() {
  return screen.getByRole("button", { name: /Save|Uploading.../ });
}

beforeEach(() => {
  uploadWithToast.mockReset();
  apiUploadFile.mockReset();
  useCommentDraftStore.setState({ drafts: {} });
  editorDefaultValues.values = [];
});

describe("comment edit — draft snapshot", () => {
  it("does not feed the persisted edit draft back as a new editor default", async () => {
    renderCard();
    await startEditing();

    fireEvent.change(screen.getByTestId("editor"), {
      target: { value: "test.de" },
    });

    expect(
      useCommentDraftStore
        .getState()
        .getDraft("edit:issue-1:comment-1"),
    ).toBe("test.de");
    expect(editorDefaultValues.values.at(-1)).toBe("Original body");
  });
});

describe("comment edit — content conflict", () => {
  it("preserves the original save base when the thread is collapsed during an edit", async () => {
    const { onEdit, rerenderCard } = renderCard();
    await startEditing();
    fireEvent.change(screen.getByTestId("editor"), { target: { value: "My local edit" } });

    fireEvent.click(screen.getByRole("button", { name: "Collapse thread" }));
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    rerenderCard({ entry: { ...entry, content: "An edit from another session", revision: 8 } });
    fireEvent.click(screen.getByRole("button", { name: "Expand thread" }));
    fireEvent.click(getSaveButton());

    await waitFor(() =>
      expect(onEdit).toHaveBeenCalledWith("comment-1", "My local edit", [], undefined, "Original body"),
    );
    await waitFor(() => expect(screen.queryByTestId("editor")).not.toBeInTheDocument());
  });

  it("keeps the local draft visible and resubmits with the captured content", async () => {
    const onEdit = vi.fn().mockRejectedValue({
      body: { code: "revision_conflict" },
    });
    renderCard(onEdit);
    await startEditing();

    fireEvent.change(screen.getByTestId("editor"), {
      target: { value: "My local edit" },
    });
    fireEvent.click(getSaveButton());

    await waitFor(() =>
      expect(onEdit).toHaveBeenCalledWith(
        "comment-1",
        "My local edit",
        [],
        undefined,
        "Original body",
      ),
    );
    expect(await screen.findByText("The comment was changed concurrently. Compare both versions.")).toBeVisible();
    expect(screen.getByText("My local edit")).toBeVisible();
    expect(screen.getByTestId("editor")).toBeVisible();
    expect(
      useCommentDraftStore.getState().getDraft("edit:issue-1:comment-1"),
    ).toBe("My local edit");
  });

  it("loads the server version into the editor when the user takes theirs", async () => {
    const onEdit = vi.fn().mockRejectedValue({
      body: { code: "revision_conflict" },
    });
    renderCard(onEdit);
    await startEditing();

    fireEvent.change(screen.getByTestId("editor"), {
      target: { value: "My local edit" },
    });
    fireEvent.click(getSaveButton());
    expect(
      await screen.findByText("The comment was changed concurrently. Compare both versions."),
    ).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Use the latest version" }));

    await waitFor(() =>
      expect(
        screen.queryByText("The comment was changed concurrently. Compare both versions."),
      ).not.toBeInTheDocument(),
    );
    // The draft is replaced by the server body, and the editor shows it — a
    // dirty editor ignores prop-driven content, so this proves adoptContent ran.
    expect((screen.getByTestId("editor") as HTMLTextAreaElement).value).toBe("Original body");
    expect(
      useCommentDraftStore.getState().getDraft("edit:issue-1:comment-1"),
    ).toBe("Original body");
    // Taking the server version is local-only: the server already holds it.
    expect(onEdit).toHaveBeenCalledTimes(1);
  });
});

// MUL-4808 — comment edit had no upload gate: saving mid-upload persisted the
// edit with the pending image stripped out of the body and its id unbound.
describe("comment edit — upload submit gate", () => {
  function startPendingUpload(container: HTMLElement) {
    let resolveUpload!: (att: Attachment) => void;
    apiUploadFile.mockImplementationOnce(
      () => new Promise<Attachment>((resolve) => { resolveUpload = resolve; }),
    );
    const input = container.querySelector('input[type="file"]');
    if (!input) throw new Error("Expected a file input to render");
    fireEvent.change(input, {
      target: { files: [new File(["x"], "shot.png", { type: "image/png" })] },
    });
    return { resolve: (att: Attachment) => resolveUpload(att) };
  }

  it("disables Save while an upload is in flight and re-enables once it settles", async () => {
    const { container } = renderCard();
    await startEditing();
    fireEvent.change(screen.getByTestId("editor"), { target: { value: "Edited body" } });

    const pending = startPendingUpload(container);

    await waitFor(() => expect(getSaveButton()).toBeDisabled());
    expect(getSaveButton()).toHaveAttribute("aria-busy", "true");

    await act(async () => {
      pending.resolve({
        id: "att-1",
        url: "https://cdn.example/att-1.png",
        download_url: "https://cdn.example/att-1.png",
        markdown_url: "https://cdn.example/att-1.png",
        filename: "shot.png",
        content_type: "image/png",
        size_bytes: 1,
      } as unknown as Attachment);
    });

    await waitFor(() => expect(getSaveButton()).not.toBeDisabled());
  });

  // The editor unmounts on Cancel, taking the pending upload's node with it,
  // while the gate state lives on the surviving card. Re-entering edit must
  // come back usable — not stuck on the dead editor's last answer.
  it("does not stay gated after cancelling edit mid-upload and re-entering", async () => {
    const { container } = renderCard();
    await startEditing();
    fireEvent.change(screen.getByTestId("editor"), { target: { value: "Edited body" } });

    startPendingUpload(container);
    await waitFor(() => expect(getSaveButton()).toBeDisabled());

    // Cancel stays available during an upload, so this is reachable.
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByTestId("editor")).toBeNull());

    await startEditing();
    await waitFor(() => expect(getSaveButton()).not.toBeDisabled());
    expect(getSaveButton()).not.toHaveAttribute("aria-busy");
  });

  it("blocks the Cmd+Enter save path while an upload is in flight", async () => {
    const { container, onEdit } = renderCard();
    await startEditing();
    const editor = screen.getByTestId("editor");
    fireEvent.change(editor, { target: { value: "Edited body" } });

    startPendingUpload(container);

    // Cmd+Enter reaches saveEdit without ever consulting the Save button.
    fireEvent.keyDown(editor, { key: "Enter", metaKey: true });
    await Promise.resolve();
    expect(onEdit).not.toHaveBeenCalled();
  });
});

// Keep the real card, annotation hook, reply composer and submit wiring together.
// Source parsing and persistence boundary matrices live in their own suites.
describe("comment thread — selection reply", () => {
  it.each([[false, "agent", "agent-1", "comment", "lower"], [true, "agent", "agent-1", "comment", "lower"], [false, "member", "user-1", "comment", "lower"], [false, "member", "other-user", "comment", "lower"], [false, "member", "user-1", "note", "lower"], [false, "agent", "agent-1", "comment", "popup-button"], [false, "agent", "agent-1", "comment", "popup-shortcut"]] as const)("replies to the first annotated comment and clears overlays (open: %s, author: %s %s, type: %s, send: %s)", async (keepNoteOpen, actorType, actorId, commentType, sendFrom) => {
    Object.defineProperty(document.documentElement, "clientWidth", { configurable: true, value: 1024 });
    Object.defineProperty(document.documentElement, "clientHeight", { configurable: true, value: 768 });
    vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockReturnValue(new DOMRect(10, 10, 600, 400));
    Range.prototype.getBoundingClientRect = vi.fn(() => new DOMRect(20, 30, 120, 20));
    Range.prototype.getClientRects = vi.fn(() => [] as unknown as DOMRectList);
    const store = useCommentDraftStore.getState();
    store.setDraft("new:issue-1", "Task-level draft");
    store.setDraft("reply:issue-1:other-thread", "Other thread draft");
    const taskDraft = useCommentDraftStore.getState().drafts["new:issue-1"];
    const onReply = vi.fn().mockResolvedValue("published-reply");
    const child: TimelineEntry = { ...entry, id: "agent-child", parent_id: entry.id, actor_type: actorType, actor_id: actorId, comment_type: commentType, content: "Selected agent text" };
    const { container } = renderCard(undefined, { replies: [child], onReply });
    const source = container.querySelector<HTMLElement>('[data-comment-content="agent-child"]')!;
    expect(source).toHaveAttribute("role", "group");
    expect(source.getAttribute("aria-label")).toMatch(/^Comment by .+/);
    expect(source).toHaveAttribute("tabindex", "0");
    fireEvent.pointerDown(source);
    fireEvent.mouseDown(source);
    const range = document.createRange();
    range.selectNodeContents(source);
    act(() => { window.getSelection()!.removeAllRanges(); window.getSelection()!.addRange(range); });
    fireEvent.pointerUp(source);
    fireEvent.mouseUp(source);
    fireEvent.click(source);
    fireEvent.click(await screen.findByRole("button", { name: "Add to reply" }));
    fireEvent.change(await screen.findByRole("textbox", { name: "Comment" }), { target: { value: "Reply-specific note" } });
    expect(useCommentDraftStore.getState().getAnnotations("reply:issue-1:comment-1")).toHaveLength(0);
    if (sendFrom === "lower") fireEvent.click(screen.getByRole("button", { name: "Add annotation" }));
    if (keepNoteOpen) {
      fireEvent.click(await screen.findByRole("button", { name: "Edit annotation 1" }));
      fireEvent.change(await screen.findByRole("textbox", { name: "Comment" }), { target: { value: "Unconfirmed edit" } });
    }
    if (sendFrom === "lower") expect(container.querySelector('[data-annotation-thread="reply:issue-1:comment-1"]')).toHaveTextContent("1 annotation");
    expect(screen.queryByRole("button", { name: "Done" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Preview reply" })).not.toBeInTheDocument();
    if (sendFrom === "popup-shortcut") fireEvent.keyDown(screen.getByRole("textbox", { name: "Comment" }), { key: "Enter", ctrlKey: true });
    else fireEvent.click(within(sendFrom === "lower" ? container : document.querySelector<HTMLElement>("[data-reply-annotation-overlay]")!).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith("agent-child", "> Selected agent text\n\nReply-specific note", undefined, undefined, undefined);
    await waitFor(() => {
      expect(useCommentDraftStore.getState().getAnnotations("reply:issue-1:comment-1")).toHaveLength(0);
      expect(document.querySelector("[data-reply-annotation-overlay]")).not.toBeInTheDocument();
    });
    expect(useCommentDraftStore.getState().drafts["new:issue-1"]).toBe(taskDraft);
    expect(useCommentDraftStore.getState().getDraft("reply:issue-1:other-thread")).toBe("Other thread draft");
  });

  it.each([false, true])("blocks lower and popup sends when the fixed target is gone (tombstone: %s)", async (tombstone) => {
    const draftKey = "reply:issue-1:comment-1";
    const store = useCommentDraftStore.getState();
    const annotation = { id: "saved", sourceCommentId: "agent-child", sourceActorName: "Agent B", quote: "Saved quote", start: 0, prefix: "", suffix: "", note: "Keep this note" };
    store.setDraft(draftKey, "Keep this body");
    store.addAnnotation(draftKey, annotation);
    const other = { ...annotation, id: "other", sourceCommentId: entry.id, sourceActorName: "Ada", quote: entry.content!, note: "Keep this other note" };
    store.addAnnotation(draftKey, other);
    const onReply = vi.fn().mockResolvedValue("should-not-send");
    const deletedChild = { ...entry, id: "agent-child", parent_id: entry.id, deleted_at: "2026-11-09T00:00:00Z", content: "" };
    const { container } = renderCard(undefined, { replies: tombstone ? [deletedChild] : [], onReply });
    expect(await screen.findByRole("alert")).toHaveTextContent("The reply target was deleted");
    expect(within(container).getByRole("button", { name: "Send" })).toBeDisabled();
    fireEvent.keyDown(within(container).getByTestId("editor"), { key: "Enter", ctrlKey: true });
    fireEvent.click(screen.getByRole("button", { name: "2 annotations" }));
    fireEvent.click(within(screen.getByRole("dialog", { name: "2 annotations" })).getByRole("button", { name: "Edit annotation 2" }));
    const input = await screen.findByRole("textbox", { name: "Comment" });
    const popup = within(input.closest("[data-reply-annotation-overlay]")! as HTMLElement);
    expect(popup.getByRole("button", { name: "Send all" })).toBeDisabled();
    expect(popup.getByText(/The reply target was deleted/)).toBeVisible();
    expect(popup.getByRole("button", { name: "Save annotation" })).toBeEnabled();
    fireEvent.change(input, { target: { value: "Unconfirmed edit" } });
    fireEvent.keyDown(input, { key: "Enter", ctrlKey: true });
    await act(async () => {});
    expect(onReply).not.toHaveBeenCalled();
    expect(useCommentDraftStore.getState().getDraft(draftKey)).toBe("Keep this body");
    expect(useCommentDraftStore.getState().getAnnotations(draftKey)).toEqual([annotation, other]);
    expect(input).toHaveValue("Unconfirmed edit");
  });
});

// A reply typed straight into the thread box is a
// thread_input reply; the Reply action aims the box at one comment instead.
describe("thread reply source", () => {
  async function openReplyEditor(container: HTMLElement) {
    fireEvent.click(within(container).getByTestId("reply-composer-shell"));
    return within(container).findByTestId("editor");
  }

  async function chooseReplyFromMenu(menuIndex: number) {
    const triggers = document.querySelectorAll('button[aria-haspopup="menu"]');
    fireEvent.click(triggers[menuIndex]!);
    fireEvent.click(await screen.findByRole("menuitem", { name: "Reply" }));
  }

  const child: TimelineEntry = { ...entry, id: "agent-child", parent_id: entry.id, actor_type: "agent", actor_id: "agent-1", content: "Agent reply" };

  it("sends thread_input for a reply typed into the thread box", async () => {
    const onReply = vi.fn().mockResolvedValue("reply-1");
    const { container } = renderCard(undefined, { replies: [child], onReply });
    fireEvent.change(await openReplyEditor(container), { target: { value: "approved" } });
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith(entry.id, "approved", undefined, undefined, undefined, undefined, "thread_input");
  });

  it.each([
    { name: "root", menuIndex: 0, target: entry.id },
    { name: "nested reply", menuIndex: 1, target: "agent-child" },
  ])("aims the box at the comment whose Reply action was used ($name)", async ({ menuIndex, target }) => {
    const onReply = vi.fn().mockResolvedValue("reply-1");
    const { container } = renderCard(undefined, { replies: [child], onReply });
    await chooseReplyFromMenu(menuIndex);
    expect(await within(container).findByText("Replying to Ada")).toBeInTheDocument();
    fireEvent.change(await within(container).findByTestId("editor"), { target: { value: "why?" } });
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith(target, "why?", undefined, undefined, undefined);
    // An accepted reply returns the box to the thread.
    await waitFor(() => expect(within(container).queryByText("Replying to Ada")).not.toBeInTheDocument());
  });

  it("keeps the aim with the draft when the card unmounts and remounts", async () => {
    const first = renderCard(undefined, { replies: [child] });
    await chooseReplyFromMenu(1);
    fireEvent.change(await within(first.container).findByTestId("editor"), { target: { value: "still for you" } });
    first.unmount();

    const onReply = vi.fn().mockResolvedValue("reply-1");
    const { container } = renderCard(undefined, { replies: [child], onReply });
    expect(await within(container).findByText("Replying to Ada")).toBeInTheDocument();
    fireEvent.change(within(container).getByTestId("editor"), { target: { value: "still for you" } });
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith("agent-child", "still for you", undefined, undefined, undefined);
    await waitFor(() => expect(useCommentDraftStore.getState().drafts["reply:issue-1:comment-1"]).toBeUndefined());
  });

  it("blocks sending to a deleted aim until the author returns to the thread", async () => {
    useCommentDraftStore.getState().setReplyAim("reply:issue-1:comment-1", { commentId: "agent-child", actorName: "Agent B" });
    useCommentDraftStore.getState().setDraft("reply:issue-1:comment-1", "decision");
    const onReply = vi.fn().mockResolvedValue("reply-1");
    const deletedChild = { ...child, deleted_at: "2026-11-09T00:00:00Z", content: "" };
    const { container } = renderCard(undefined, { replies: [deletedChild], onReply });
    expect(await within(container).findByRole("alert")).toHaveTextContent("The comment you were replying to was deleted");
    expect(within(container).getByRole("button", { name: "Send" })).toBeDisabled();
    fireEvent.click(within(container).getByRole("button", { name: "Reply to the thread instead" }));
    fireEvent.change(within(container).getByTestId("editor"), { target: { value: "decision" } });
    await waitFor(() => expect(within(container).getByRole("button", { name: "Send" })).toBeEnabled());
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith(entry.id, "decision", undefined, undefined, undefined, undefined, "thread_input");
  });

  it("blocks sending to an aimed root once the root is deleted", async () => {
    useCommentDraftStore.getState().setReplyAim("reply:issue-1:comment-1", { commentId: entry.id, actorName: "Ada" });
    useCommentDraftStore.getState().setDraft("reply:issue-1:comment-1", "decision");
    const onReply = vi.fn().mockResolvedValue("reply-1");
    const deletedRoot = { ...entry, deleted_at: "2026-11-09T00:00:00Z", content: "" } as TimelineEntry;
    const { container } = renderCard(undefined, { entry: deletedRoot, replies: [child], onReply });
    expect(await within(container).findByRole("alert")).toHaveTextContent("The comment you were replying to was deleted");
    expect(within(container).getByRole("button", { name: "Send" })).toBeDisabled();
    fireEvent.click(within(container).getByRole("button", { name: "Reply to the thread instead" }));
    fireEvent.change(within(container).getByTestId("editor"), { target: { value: "decision" } });
    await waitFor(() => expect(within(container).getByRole("button", { name: "Send" })).toBeEnabled());
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith(entry.id, "decision", undefined, undefined, undefined, undefined, "thread_input");
  });

  it("keeps the draft when the aim changes while runs are being stopped", async () => {
    let release!: (ok: boolean) => void;
    stopRuns.hold = new Promise<boolean>((resolve) => { release = resolve; });
    try {
      const onReply = vi.fn().mockResolvedValue("reply-1");
      const { container } = renderCard(undefined, { replies: [child], onReply });
      await chooseReplyFromMenu(1);
      fireEvent.change(await within(container).findByTestId("editor"), { target: { value: "for the agent" } });
      fireEvent.click(within(container).getByRole("button", { name: "Send" }));
      await chooseReplyFromMenu(0);
      await waitFor(() => expect(useCommentDraftStore.getState().drafts["reply:issue-1:comment-1"]?.replyAim?.commentId).toBe(entry.id));
      expect(onReply).not.toHaveBeenCalled();
      await act(async () => { release(true); });
      await act(async () => {});
      expect(onReply.mock.calls).toEqual([]);
      expect(useCommentDraftStore.getState().getDraft("reply:issue-1:comment-1")).toBe("for the agent");
      expect(useCommentDraftStore.getState().drafts["reply:issue-1:comment-1"]?.replyAim?.commentId).toBe(entry.id);
    } finally {
      stopRuns.hold = null;
    }
  });

  // The check reads the draft store, not the card
  // that started the send, so a remount meanwhile cannot carry the old
  // submission to the new target.
  it("does not send to a new target after the card remounts during the stop", async () => {
    let release!: (ok: boolean) => void;
    stopRuns.hold = new Promise<boolean>((resolve) => { release = resolve; });
    try {
      const onReply = vi.fn().mockResolvedValue("reply-1");
      const first = renderCard(undefined, { replies: [child], onReply });
      await chooseReplyFromMenu(1);
      fireEvent.change(await within(first.container).findByTestId("editor"), { target: { value: "for the agent" } });
      fireEvent.click(within(first.container).getByRole("button", { name: "Send" }));
      first.unmount();
      act(() => { useCommentDraftStore.getState().setReplyAim("reply:issue-1:comment-1", null); });
      const remountedReply = vi.fn().mockResolvedValue("reply-2");
      renderCard(undefined, { replies: [child], onReply: remountedReply });
      await act(async () => { release(true); });
      await act(async () => {});
      expect(onReply.mock.calls).toEqual([]);
      expect(remountedReply.mock.calls).toEqual([]);
      expect(useCommentDraftStore.getState().getDraft("reply:issue-1:comment-1")).toBe("for the agent");
    } finally {
      stopRuns.hold = null;
    }
  });

  // The same target deleted while runs are being
  // stopped. The draft does not change, so only the thread's latest state can
  // tell: the send is cancelled and the draft kept, whether the card stays
  // mounted or is replaced by a new one.
  describe.each([
    { target: "a reply", menuIndex: 1, deleted: (): Partial<ComponentProps<typeof CommentCard>> =>
      ({ replies: [{ ...child, deleted_at: "2026-11-09T00:00:00Z", content: "" }] }) },
    { target: "the aimed root", menuIndex: 0, deleted: (): Partial<ComponentProps<typeof CommentCard>> =>
      ({ entry: { ...entry, deleted_at: "2026-11-09T00:00:00Z", content: "" } as TimelineEntry }) },
  ])("when $target is deleted while runs are being stopped", ({ menuIndex, deleted }) => {
    async function startHeldSend(onReply: ComponentProps<typeof CommentCard>["onReply"]) {
      const view = renderCard(undefined, { replies: [child], onReply });
      await chooseReplyFromMenu(menuIndex);
      fireEvent.change(await within(view.container).findByTestId("editor"), { target: { value: "for the agent" } });
      fireEvent.click(within(view.container).getByRole("button", { name: "Send" }));
      return view;
    }

    it("cancels the send in the same card", async () => {
      let release!: (ok: boolean) => void;
      stopRuns.hold = new Promise<boolean>((resolve) => { release = resolve; });
      try {
        const onReply = vi.fn().mockResolvedValue("reply-1");
        const view = await startHeldSend(onReply);
        view.rerenderCard(deleted());
        await act(async () => { release(true); });
        await act(async () => {});
        expect(onReply.mock.calls).toEqual([]);
        expect(useCommentDraftStore.getState().getDraft("reply:issue-1:comment-1")).toBe("for the agent");
      } finally {
        stopRuns.hold = null;
      }
    });

    it("cancels the send when a new card replaces the old one", async () => {
      let release!: (ok: boolean) => void;
      stopRuns.hold = new Promise<boolean>((resolve) => { release = resolve; });
      try {
        const onReply = vi.fn().mockResolvedValue("reply-1");
        const first = await startHeldSend(onReply);
        first.unmount();
        const remountedReply = vi.fn().mockResolvedValue("reply-2");
        const second = renderCard(undefined, { replies: [child], onReply: remountedReply, ...deleted() });
        expect(await within(second.container).findByRole("alert")).toHaveTextContent("The comment you were replying to was deleted");
        await act(async () => { release(true); });
        await act(async () => {});
        expect(onReply.mock.calls).toEqual([]);
        expect(remountedReply.mock.calls).toEqual([]);
        expect(useCommentDraftStore.getState().getDraft("reply:issue-1:comment-1")).toBe("for the agent");
      } finally {
        stopRuns.hold = null;
      }
    });
  });

  it("returns to a thread_input reply when the aim is cleared", async () => {
    const onReply = vi.fn().mockResolvedValue("reply-1");
    const { container } = renderCard(undefined, { replies: [child], onReply });
    await chooseReplyFromMenu(1);
    fireEvent.click(await within(container).findByRole("button", { name: "Reply to the thread instead" }));
    await waitFor(() => expect(within(container).queryByText("Replying to Ada")).not.toBeInTheDocument());
    fireEvent.change(await within(container).findByTestId("editor"), { target: { value: "for the owner" } });
    fireEvent.click(within(container).getByRole("button", { name: "Send" }));
    await waitFor(() => expect(onReply).toHaveBeenCalledTimes(1));
    expect(onReply).toHaveBeenCalledWith(entry.id, "for the owner", undefined, undefined, undefined, undefined, "thread_input");
  });
});
