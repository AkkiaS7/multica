// Scenario for scripts/motion/capture.mjs: the "Replying to <name>" caption a
// thread's reply box shows after a comment's Reply action, and its way back to
// the whole thread (PanelDisclosure above the reply editor).
//
//   make env-exec ARGS="-- node scripts/dev-fixtures.mjs all"
//   make env-exec ARGS="-- node scripts/motion/capture.mjs scripts/motion/reply-aim-caption.mjs --out ../motion/reply-aim-caption"
//
// It needs an issue with a thread started by an agent comment. The scenario
// opens the first one it finds, aims the reply box at the thread's first
// comment and returns to the thread. It also saves two screenshots of the
// recipients the box previews: typed straight into the box, and aimed at the
// agent's comment.
//
// Scenario options: --locale zh-CN (default en-US).

const CARD = '[data-mc="comment"][data-author-type="agent"]';
const COMPOSER = `${CARD} .group\\/editor`;
const CLEAR_AIM = `${CARD} button[aria-label="Reply to the thread instead"]`;
// The caption opens above the editor and pushes it down. Sample the editor's
// top, not the composer's height: opening the actions menu takes focus from
// the editor, which hides the send row below it.
const EDITOR = `${CARD} [contenteditable="true"]`;
const TARGETS = { editor: EDITOR };

const PASSES = [
  { name: "motion", options: {} },
  { name: "reduced motion", options: { reducedMotion: true }, reduced: true },
];

const list = (res, key) => (Array.isArray(res) ? res : (res?.[key] ?? res?.items ?? []));

async function findAgentThread(api) {
  for (const issue of list(await api("GET", "/api/issues?limit=50"), "issues")) {
    const comments = list(await api("GET", `/api/issues/${issue.id}/comments`), "comments");
    if (comments.some((c) => c.author_type === "agent" && !c.parent_id)) return issue;
  }
  throw new Error('no thread started by an agent; run `make env-exec ARGS="-- node scripts/dev-fixtures.mjs all"` and post an agent comment');
}

async function openThread(open, identifier, options) {
  const page = await open(`/issues/${identifier}`, options);
  const card = page.locator(CARD).first();
  await card.waitFor({ timeout: 60000 });
  await card.scrollIntoViewIfNeeded();
  // Mount the real editor so the sampled box is the composer, not its shell.
  await card.getByTestId("reply-composer-shell").click();
  await page.locator(COMPOSER).first().waitFor({ timeout: 30000 });
  await page.waitForTimeout(1200); // fonts, queries, entry transitions
  return { page, card };
}

async function aimAtRoot(page, card) {
  // The actions button shows on hover.
  const trigger = card.locator('button[aria-haspopup="menu"]').first();
  await trigger.hover({ force: true });
  await trigger.click({ force: true });
  await page.getByRole("menuitem", { name: "Reply" }).click();
}

export default async function replyAimCaption({ open, sample, record, check, checks, api, args, out, log }) {
  const at = args.indexOf("--locale");
  const locale = at >= 0 ? args[at + 1] : "en-US";
  const { track, monotonic, animated, instant } = checks;
  const issue = await findAgentThread(api);
  log(`thread on ${issue.identifier}`);

  for (const pass of PASSES) {
    const { page, card } = await openThread(open, issue.identifier, { ...pass.options, locale });

    const openFrames = await sample(page, `${pass.name}, aim at a comment`, TARGETS, async () => {
      await aimAtRoot(page, card);
      await page.locator(CLEAR_AIM).waitFor();
    }, { quietMs: 450 });
    const opened = track(openFrames, "editor", "y");
    check(`${pass.name}, aim: editor moves down one way`, monotonic(opened));
    check(`${pass.name}, aim: caption ${pass.reduced ? "appears instantly" : "eases in"}`, pass.reduced ? instant(opened) : animated(opened));

    const closeFrames = await sample(page, `${pass.name}, back to the thread`, TARGETS, () => page.click(CLEAR_AIM), { quietMs: 450 });
    const closed = track(closeFrames, "editor", "y");
    check(`${pass.name}, clear: editor moves back up one way`, monotonic(closed));
    check(`${pass.name}, clear: caption ${pass.reduced ? "leaves instantly" : "eases out"}`, pass.reduced ? instant(closed) : animated(closed));
    await page.context().close();
  }

  // Recorded in its own pass: screenshots delay animation frames.
  const { page, card } = await openThread(open, issue.identifier, { locale });
  const box = await card.boundingBox();
  const composerBox = await page.locator(COMPOSER).first().boundingBox();
  const top = Math.max(box.y, composerBox.y - 160);
  const clip = { x: box.x - 8, y: top - 8, width: box.width + 16, height: composerBox.y + composerBox.height - top + 120 };
  await record(page, "reply-aim-caption", clip, async () => {
    await page.waitForTimeout(400);
    await aimAtRoot(page, card);
    await page.locator(CLEAR_AIM).waitFor();
    await page.waitForTimeout(900);
    await page.click(CLEAR_AIM);
    await page.waitForTimeout(900);
  });

  // Who the reply reaches: typed straight into the box, then aimed at the
  // agent's comment. The preview chips under the box name the recipients.
  await page.locator(`${CARD} [contenteditable="true"]`).first().fill("Can you take a look?");
  await page.waitForTimeout(1500);
  await page.screenshot({ path: `${out}/thread-box-reply.png`, clip: { ...clip, height: clip.height + 40 } });
  await aimAtRoot(page, card);
  await page.locator(CLEAR_AIM).waitFor();
  await page.waitForTimeout(1500);
  await page.screenshot({ path: `${out}/aimed-reply.png`, clip: { ...clip, height: clip.height + 40 } });
}
