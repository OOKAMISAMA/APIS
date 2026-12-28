import assert from "node:assert/strict";
import { describe, it } from "node:test";
import React from "react";
import { renderToStaticMarkup } from "react-dom/server";
import {
  ApprovalDock,
  ApprovalDockView,
  type ApprovalActionResult,
  type ApprovalDockProps,
} from "@/components/ApprovalDock";
import { InlineApprovalAnchor } from "@/components/InlineApprovalAnchor";
import { ToolCallGroup } from "@/pages/workbench/components/ToolCallGroup";
import type { ToolCardItem, WorkbenchNode } from "@/pages/workbench/types";
import {
  applyApprovalDraftChange,
  buildCommandPreviewMeta,
  createInitialApprovalDockState,
  evaluateApproveGuard,
  isApprovalBoundToSession,
  isSelfHandledApprovalId,
  reconcileApprovalDockState,
  resolveDockKeyboardAction,
  selectPendingSessionApprovals,
  validateModifiedCommandDraft,
  type ApprovalDockLocalState,
  type ExternalFocusRequest,
  type PendingApprovalItem,
} from "@/utils/approvalDockHelpers";

// ============================================================================
// Lightweight React Element Tree Traversal & Interactive Dock Harness
// ============================================================================

type AnyElement = React.ReactElement<Record<string, unknown>>;

function isReactElement(node: unknown): node is AnyElement {
  return Boolean(
    node &&
      typeof node === "object" &&
      "type" in (node as object) &&
      "props" in (node as object)
  );
}

function collectMatching(
  node: unknown,
  predicate: (el: AnyElement) => boolean,
  acc: AnyElement[] = []
): AnyElement[] {
  if (Array.isArray(node)) {
    for (const child of node) {
      collectMatching(child, predicate, acc);
    }
    return acc;
  }
  if (!isReactElement(node)) {
    return acc;
  }
  if (predicate(node)) {
    acc.push(node);
  }
  if (typeof node.type === "function") {
    // Expand pure functional components without hooks (e.g. InlineApprovalAnchor)
    // only when not an icon component; ApprovalDockView itself is expanded at root.
  }
  const children = node.props?.children;
  if (children !== undefined) {
    collectMatching(children, predicate, acc);
  }
  return acc;
}

function findByTestId(tree: unknown, testId: string): AnyElement | null {
  const matches = collectMatching(
    tree,
    (el) => el.props?.["data-testid"] === testId
  );
  return matches[0] ?? null;
}

function extractText(node: unknown): string {
  if (typeof node === "string" || typeof node === "number") {
    return String(node);
  }
  if (Array.isArray(node)) {
    return node.map(extractText).join("");
  }
  if (isReactElement(node)) {
    return extractText(node.props?.children);
  }
  return "";
}

function fireClick(el: AnyElement | null): void {
  assert.ok(el, "Expected element to exist before clicking");
  if (el.props.disabled === true) {
    return;
  }
  const onClick = el.props.onClick as (() => void) | undefined;
  assert.ok(typeof onClick === "function", "Expected element to have onClick");
  if (typeof onClick === "function") {
    onClick();
  }
}

function fireChange(el: AnyElement | null, value: string): void {
  assert.ok(el, "Expected input/textarea element to exist before changing");
  const onChange = el.props.onChange as
    | ((e: { target: { value: string; checked?: boolean } }) => void)
    | undefined;
  assert.ok(
    typeof onChange === "function",
    "Expected element to have onChange"
  );
  if (typeof onChange === "function") {
    onChange({ target: { value } });
  }
}

function fireKeyDown(
  el: AnyElement | null,
  key: string
): { prevented: boolean } {
  assert.ok(el, "Expected element to exist before keyDown");
  let prevented = false;
  const onKeyDown = el.props.onKeyDown as
    | ((e: { key: string; preventDefault: () => void }) => void)
    | undefined;
  if (typeof onKeyDown === "function") {
    onKeyDown({
      key,
      preventDefault: () => {
        prevented = true;
      },
    });
  }
  return { prevented };
}

interface HarnessOptions {
  activeSessionId: string;
  items: PendingApprovalItem[];
  submittingIds?: Set<string>;
  externalFocusRequest?: ExternalFocusRequest | null;
  serverClockOffsetMs?: number;
  nowMs?: number;
  onJumpToAnchor?: (anchorMessageId: string, approvalId: string) => void;
  onApprove?: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  onApproveModified?: (
    item: PendingApprovalItem,
    modifiedCommand: string
  ) => Promise<ApprovalActionResult>;
  onReject?: (item: PendingApprovalItem) => Promise<ApprovalActionResult>;
  onConcurrentResolved?: (approvalId: string) => void;
}

/**
 * Interactive test harness driving the exact `ApprovalDockView` JSX tree and
 * the exact same pure reconciliation + security guard functions used by `<ApprovalDock />`.
 */
function createApprovalDockHarness(initial: HarnessOptions) {
  let activeSessionId = initial.activeSessionId;
  let items = initial.items;
  let submittingIds = initial.submittingIds ?? new Set<string>();
  let externalFocusRequest = initial.externalFocusRequest ?? null;
  const serverClockOffsetMs = initial.serverClockOffsetMs ?? 0;
  let nowMs = initial.nowMs ?? Date.now();
  const inFlight = new Set<string>();
  const selfResolved = new Set<string>();

  const onJumpToAnchor = initial.onJumpToAnchor ?? (() => {});
  const onApprove = initial.onApprove ?? (async () => ({ ok: true }));
  const onApproveModified =
    initial.onApproveModified ?? (async () => ({ ok: true }));
  const onReject = initial.onReject ?? (async () => ({ ok: true }));
  const onConcurrentResolved = initial.onConcurrentResolved ?? (() => {});

  let state: ApprovalDockLocalState = createInitialApprovalDockState(
    activeSessionId,
    items
  );

  const pendingPromises: Promise<unknown>[] = [];

  function reconcileNow() {
    const res = reconcileApprovalDockState(state, {
      activeSessionId,
      items,
      externalFocusRequest,
    });
    state = res.nextState;
    const concurrentId =
      res.concurrentEditedRemovedId ?? res.concurrentRemovedId;
    if (
      concurrentId &&
      !isSelfHandledApprovalId(concurrentId, {
        inFlightIds: inFlight,
        submittingIds,
        selfResolvedIds: selfResolved,
      })
    ) {
      onConcurrentResolved(concurrentId);
    }
  }

  function renderTree(): AnyElement | null {
    reconcileNow();
    const el = ApprovalDockView({
      activeSessionId,
      items,
      state,
      submittingIds,
      localSubmittingIds: new Set(inFlight),
      nowMs,
      serverClockOffsetMs,
      focusPulse: false,
      onSelectApprovalId: (id) => {
        state = {
          ...state,
          selectedApprovalId: id,
          editingApprovalId:
            state.editingApprovalId && state.editingApprovalId !== id
              ? null
              : state.editingApprovalId,
        };
      },
      onSetCollapsed: (collapsed) => {
        state = { ...state, isCollapsed: collapsed };
      },
      onStartEdit: (item) => {
        if (!item.editable) return;
        state = {
          ...state,
          editingApprovalId: item.approvalId,
          draftByApprovalId:
            item.approvalId in state.draftByApprovalId
              ? state.draftByApprovalId
              : { ...state.draftByApprovalId, [item.approvalId]: item.command },
        };
      },
      onCancelEdit: () => {
        const nextErrors = { ...state.errorByApprovalId };
        if (state.editingApprovalId) {
          delete nextErrors[state.editingApprovalId];
        }
        state = {
          ...state,
          editingApprovalId: null,
          errorByApprovalId: nextErrors,
        };
      },
      onChangeDraft: (id, nextDraft) => {
        state = applyApprovalDraftChange(state, id, nextDraft);
      },
      onToggleExpandCommand: (id, expanded) => {
        state = {
          ...state,
          expandedCommandIds: { ...state.expandedCommandIds, [id]: expanded },
        };
      },
      onToggleL3Confirm: (id, confirmed) => {
        state = {
          ...state,
          l3ConfirmedIds: { ...state.l3ConfirmedIds, [id]: confirmed },
        };
      },
      onJumpToAnchor,
      onApproveClick: (item) => {
        if (!isApprovalBoundToSession(item, activeSessionId)) return;
        const preview = buildCommandPreviewMeta(item.command);
        const guard = evaluateApproveGuard({
          item,
          activeSessionId,
          isTruncated: preview.isTruncated,
          isCommandExpanded: Boolean(state.expandedCommandIds[item.approvalId]),
          isEditing: false,
          isSubmitting:
            submittingIds.has(item.approvalId) || inFlight.has(item.approvalId),
          isL3Confirmed: Boolean(state.l3ConfirmedIds[item.approvalId]),
        });
        if (!guard.canApprove) return;
        if (submittingIds.has(item.approvalId) || inFlight.has(item.approvalId)) {
          return;
        }
        inFlight.add(item.approvalId);
        const p = (async () => {
          try {
            const res = await onApprove(item);
            if (!res.ok) {
              state = {
                ...state,
                errorByApprovalId: {
                  ...state.errorByApprovalId,
                  [item.approvalId]: res.errorMessage || "批准命令失败",
                },
              };
            } else {
              selfResolved.add(item.approvalId);
            }
          } finally {
            inFlight.delete(item.approvalId);
          }
        })();
        pendingPromises.push(p);
      },
      onApproveModifiedClick: (item) => {
        if (!item.editable) return;
        if (!isApprovalBoundToSession(item, activeSessionId)) return;
        if (item.riskLevel === "L3" && !state.l3ConfirmedIds[item.approvalId]) {
          return;
        }
        const draft = state.draftByApprovalId[item.approvalId] ?? item.command;
        const validation = validateModifiedCommandDraft(draft);
        if (!validation.valid) {
          state = {
            ...state,
            errorByApprovalId: {
              ...state.errorByApprovalId,
              [item.approvalId]: validation.errorMessage || "命令内容不能为空",
            },
          };
          return;
        }
        if (submittingIds.has(item.approvalId) || inFlight.has(item.approvalId)) {
          return;
        }
        inFlight.add(item.approvalId);
        const p = (async () => {
          try {
            const res = await onApproveModified(item, draft);
            if (!res.ok) {
              state = {
                ...state,
                errorByApprovalId: {
                  ...state.errorByApprovalId,
                  [item.approvalId]:
                    res.errorMessage || "提交修改后的命令失败",
                },
              };
            } else {
              selfResolved.add(item.approvalId);
              const nextDrafts = { ...state.draftByApprovalId };
              delete nextDrafts[item.approvalId];
              state = {
                ...state,
                editingApprovalId:
                  state.editingApprovalId === item.approvalId
                    ? null
                    : state.editingApprovalId,
                draftByApprovalId: nextDrafts,
              };
            }
          } finally {
            inFlight.delete(item.approvalId);
          }
        })();
        pendingPromises.push(p);
      },
      onRejectClick: (item) => {
        if (!isApprovalBoundToSession(item, activeSessionId)) return;
        if (submittingIds.has(item.approvalId) || inFlight.has(item.approvalId)) {
          return;
        }
        inFlight.add(item.approvalId);
        const p = (async () => {
          try {
            const res = await onReject(item);
            if (!res.ok) {
              state = {
                ...state,
                errorByApprovalId: {
                  ...state.errorByApprovalId,
                  [item.approvalId]: res.errorMessage || "拒绝命令失败",
                },
              };
            } else {
              selfResolved.add(item.approvalId);
            }
          } finally {
            inFlight.delete(item.approvalId);
          }
        })();
        pendingPromises.push(p);
      },
      onDockKeyDown: (e) => {
        const action = resolveDockKeyboardAction({
          key: e.key,
          isEditing: Boolean(state.editingApprovalId),
        });
        if (action === "exit_edit") {
          e.preventDefault?.();
          state = { ...state, editingApprovalId: null };
        }
      },
    });
    return el as AnyElement | null;
  }

  function renderHtml(): string {
    const tree = renderTree();
    return tree ? renderToStaticMarkup(tree) : "";
  }

  return {
    renderTree,
    renderHtml,
    getState: () => state,
    updateProps(patch: {
      activeSessionId?: string;
      items?: PendingApprovalItem[];
      submittingIds?: Set<string>;
      externalFocusRequest?: ExternalFocusRequest | null;
      nowMs?: number;
    }) {
      if (
        patch.activeSessionId !== undefined &&
        patch.activeSessionId !== activeSessionId
      ) {
        activeSessionId = patch.activeSessionId;
        selfResolved.clear();
      }
      if (patch.items !== undefined) {
        items = patch.items;
      }
      if (patch.submittingIds !== undefined) {
        submittingIds = patch.submittingIds;
      }
      if (patch.externalFocusRequest !== undefined) {
        externalFocusRequest = patch.externalFocusRequest;
      }
      if (patch.nowMs !== undefined) {
        nowMs = patch.nowMs;
      }
      reconcileNow();
    },
    async flushPromises() {
      await Promise.all(pendingPromises.splice(0));
    },
  };
}

function makeItem(
  overrides: Partial<PendingApprovalItem> & { approvalId: string }
): PendingApprovalItem {
  return {
    sessionId: "sess_1",
    anchorMessageId: `msg_${overrides.approvalId}`,
    nodeName: "db-prod-01",
    nodeId: "node_db01",
    nodeColorToken: "purple",
    nodeStatus: "online",
    command: "systemctl reload postgresql",
    riskLevel: "L2",
    matchedRules: ["服务配置重载"],
    reasonSummary: "使 pg_hba.conf 变更生效",
    createdAtMs: 1_700_000_000_000,
    editable: true,
    ...overrides,
  };
}

// ============================================================================
// Component & Integration Test Suite (T-C01 ~ T-C09 + SEC-01 ~ SEC-06)
// ============================================================================

describe("ApprovalDock & InlineApprovalAnchor — T-C01 ~ T-C09 & SEC-01 ~ SEC-06", () => {
  it("T-C01: switches cleanly across 3 queued approvals, syncs counter/node/rules, and uses Flex layout without fixed/absolute overlay", () => {
    const items = [
      makeItem({
        approvalId: "appr_1",
        nodeName: "db-prod-01",
        matchedRules: ["服务配置重载"],
        command: "systemctl reload postgresql",
        createdAtMs: 1000,
      }),
      makeItem({
        approvalId: "appr_2",
        nodeName: "web-01",
        matchedRules: ["Nginx 热重载"],
        command: "nginx -t && systemctl reload nginx",
        createdAtMs: 2000,
      }),
      makeItem({
        approvalId: "appr_3",
        nodeName: "cache-01",
        matchedRules: ["缓存参数调整"],
        command: "redis-cli CONFIG SET maxmemory 4gb",
        createdAtMs: 3000,
      }),
    ];

    // Verify top-level stateful <ApprovalDock /> mounts cleanly via React SSR
    const ssrProps: ApprovalDockProps = {
      activeSessionId: "sess_1",
      items,
      submittingIds: new Set(),
      onJumpToAnchor: () => {},
      onApprove: async () => ({ ok: true }),
      onApproveModified: async () => ({ ok: true }),
      onReject: async () => ({ ok: true }),
    };
    const ssrHtml = renderToStaticMarkup(React.createElement(ApprovalDock, ssrProps));
    assert.ok(ssrHtml.includes('role="region"'));
    assert.ok(ssrHtml.includes('aria-label="待审批命令队列"'));
    assert.ok(ssrHtml.includes("max-h-[45dvh]"));
    assert.ok(ssrHtml.includes("md:max-h-[40vh]"));
    assert.ok(ssrHtml.includes("overflow-x-auto"));
    // Must never use fixed/absolute positioning on the dock root
    const rootClassMatch = ssrHtml.match(/<section[^>]*class="([^"]+)"/);
    assert.ok(rootClassMatch);
    const rootClasses = rootClassMatch[1].split(/\s+/);
    assert.equal(rootClasses.includes("fixed"), false);
    assert.equal(rootClasses.includes("absolute"), false);
    // SEC-05: no Approve All button
    assert.equal(ssrHtml.includes("全部批准"), false);

    // Interactive switching across 1/3 -> 2/3 -> 3/3 -> 2/3
    const h = createApprovalDockHarness({ activeSessionId: "sess_1", items });
    let tree = h.renderTree();
    assert.ok(extractText(findByTestId(tree, "approval-dock-counter")).includes("1/3"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-node-badge")).includes("db-prod-01"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-risk-badge")).includes("服务配置重载"));

    fireClick(findByTestId(tree, "approval-dock-next-btn"));
    tree = h.renderTree();
    assert.ok(extractText(findByTestId(tree, "approval-dock-counter")).includes("2/3"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-node-badge")).includes("web-01"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-risk-badge")).includes("Nginx 热重载"));

    fireClick(findByTestId(tree, "approval-dock-next-btn"));
    tree = h.renderTree();
    assert.ok(extractText(findByTestId(tree, "approval-dock-counter")).includes("3/3"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-node-badge")).includes("cache-01"));

    fireClick(findByTestId(tree, "approval-dock-prev-btn"));
    tree = h.renderTree();
    assert.ok(extractText(findByTestId(tree, "approval-dock-counter")).includes("2/3"));
  });

  it("T-C02 (SEC-03): locks button with disabled + aria-busy on submit and blocks rapid double-click replay", async () => {
    let resolveApprove!: (res: ApprovalActionResult) => void;
    let approveCalls = 0;

    const item = makeItem({ approvalId: "appr_mutex" });
    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [item],
      onApprove: () => {
        approveCalls += 1;
        return new Promise<ApprovalActionResult>((resolve) => {
          resolveApprove = resolve;
        });
      },
    });

    const initialTree = h.renderTree();
    const approveBtn = findByTestId(initialTree, "approval-dock-approve-btn");
    assert.ok(approveBtn);
    assert.equal(approveBtn.props.disabled, false);

    // Rapid synchronous double-click
    fireClick(approveBtn);
    fireClick(approveBtn);
    assert.equal(approveCalls, 1);

    // Re-rendered while in-flight must carry disabled + aria-busy="true"
    const busyTree = h.renderTree();
    const busyApproveBtn = findByTestId(busyTree, "approval-dock-approve-btn");
    const busyRejectBtn = findByTestId(busyTree, "approval-dock-reject-btn");
    assert.equal(busyApproveBtn?.props.disabled, true);
    assert.equal(busyApproveBtn?.props["aria-busy"], "true");
    assert.equal(busyRejectBtn?.props.disabled, true);
    assert.equal(busyRejectBtn?.props["aria-busy"], "true");

    resolveApprove({ ok: true });
    await h.flushPromises();

    // Unlocked after promise settles
    const afterTree = h.renderTree();
    assert.equal(
      findByTestId(afterTree, "approval-dock-approve-btn")?.props.disabled,
      false
    );
  });

  it("T-C03 (SEC-06): validates empty edit draft, renders backend errors as plain text without losing draft, and retries cleanly", async () => {
    const submittedCommands: string[] = [];
    let attempt = 0;

    const item = makeItem({
      approvalId: "appr_edit",
      command: "systemctl restart nginx",
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [item],
      onApproveModified: async (_it, cmd) => {
        attempt += 1;
        submittedCommands.push(cmd);
        if (attempt === 1) {
          return {
            ok: false,
            errorMessage: 'AST 拦截: <script>alert("xss")</script> 非法语法',
          };
        }
        return { ok: true };
      },
    });

    // Enter edit mode
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    let tree = h.renderTree();
    const textarea = findByTestId(tree, "approval-dock-edit-textarea");
    assert.ok(textarea);

    // Empty / whitespace draft blocked client-side
    fireChange(textarea, "   \n\t  ");
    fireClick(
      findByTestId(h.renderTree(), "approval-dock-approve-modified-btn")
    );
    assert.equal(submittedCommands.length, 0);
    assert.ok(
      extractText(findByTestId(h.renderTree(), "approval-dock-error")).includes(
        "不能为空"
      )
    );

    // First API submit fails -> inline plain-text error rendered (XSS escaped) and draft preserved
    const draft1 = "systemctl reload nginx && bad_cmd(";
    fireChange(findByTestId(h.renderTree(), "approval-dock-edit-textarea"), draft1);
    fireClick(
      findByTestId(h.renderTree(), "approval-dock-approve-modified-btn")
    );
    await h.flushPromises();

    const failedHtml = h.renderHtml();
    assert.equal(/<script[\s>]/i.test(failedHtml), false);
    assert.ok(failedHtml.includes("&lt;script&gt;alert(&quot;xss&quot;)&lt;/script&gt;"));
    tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-edit-textarea")?.props.value,
      draft1
    );

    // Fix draft and retry -> succeeds and clears edit state
    const draft2 = "nginx -t && systemctl reload nginx";
    fireChange(findByTestId(tree, "approval-dock-edit-textarea"), draft2);
    fireClick(
      findByTestId(h.renderTree(), "approval-dock-approve-modified-btn")
    );
    await h.flushPromises();

    assert.deepEqual(submittedCommands, [draft1, draft2]);
    assert.equal(h.getState().editingApprovalId, null);
  });

  it("T-C04 (SEC-01): blocks blind approval of 8-line truncated command until operator explicitly expands full command", async () => {
    let approveCalls = 0;
    const eightLineCmd = [
      "echo 'step 1'",
      "echo 'step 2'",
      "echo 'step 3'",
      "echo 'step 4'",
      "echo 'step 5'",
      "echo 'step 6'",
      "echo 'step 7'",
      "rm -rf /var/lib/postgresql/data",
    ].join("\n");

    const item = makeItem({
      approvalId: "appr_trunc",
      command: eightLineCmd,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [item],
      onApprove: async () => {
        approveCalls += 1;
        return { ok: true };
      },
    });

    let tree = h.renderTree();
    const expandBtn = findByTestId(tree, "approval-dock-expand-full-cmd-btn");
    assert.ok(expandBtn);
    assert.ok(extractText(expandBtn).includes("还有 4 行未显示"));

    // Preview must NOT pretend all lines are shown, and approve button MUST be disabled
    const approveBtnCollapsed = findByTestId(tree, "approval-dock-approve-btn");
    assert.equal(approveBtnCollapsed?.props.disabled, true);
    fireClick(approveBtnCollapsed);
    assert.equal(approveCalls, 0);

    // Clicking "展开完整命令" reveals hidden line 8 and unlocks approve button
    fireClick(expandBtn);
    tree = h.renderTree();
    assert.ok(
      extractText(findByTestId(tree, "approval-dock-command-pre")).includes(
        "rm -rf /var/lib/postgresql/data"
      )
    );
    const approveBtnExpanded = findByTestId(tree, "approval-dock-approve-btn");
    assert.equal(approveBtnExpanded?.props.disabled, false);

    fireClick(approveBtnExpanded);
    await h.flushPromises();
    assert.equal(approveCalls, 1);
  });

  it("T-C05 (SEC-04): blocks bare Enter/Space approval shortcuts and uses Escape solely to exit edit mode", async () => {
    let approveCalls = 0;
    let modifyCalls = 0;
    let rejectCalls = 0;

    const item = makeItem({ approvalId: "appr_kb" });
    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [item],
      onApprove: async () => {
        approveCalls += 1;
        return { ok: true };
      },
      onApproveModified: async () => {
        modifyCalls += 1;
        return { ok: true };
      },
      onReject: async () => {
        rejectCalls += 1;
        return { ok: true };
      },
    });

    // Bare Enter and Space on dock root must NOT approve or reject
    const root = findByTestId(h.renderTree(), "approval-dock");
    fireKeyDown(root, "Enter");
    fireKeyDown(root, " ");
    assert.equal(approveCalls, 0);
    assert.equal(modifyCalls, 0);
    assert.equal(rejectCalls, 0);

    // Enter inside edit textarea does NOT submit and does NOT prevent default newline
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    const textarea = findByTestId(h.renderTree(), "approval-dock-edit-textarea");
    const enterRes = fireKeyDown(textarea, "Enter");
    assert.equal(enterRes.prevented, false);
    assert.equal(modifyCalls, 0);
    assert.equal(h.getState().editingApprovalId, "appr_kb");

    // Escape exits edit mode cleanly without submitting
    const escRes = fireKeyDown(textarea, "Escape");
    assert.equal(escRes.prevented, true);
    assert.equal(h.getState().editingApprovalId, null);
    assert.equal(approveCalls, 0);
    assert.equal(modifyCalls, 0);
  });

  it("T-C06 (SEC-02): resets all local state on session switch and blocks cross-session approval submission", async () => {
    let approveCalls = 0;
    let rejectCalls = 0;

    const itemA = makeItem({ approvalId: "appr_a", sessionId: "sess_A" });
    const h = createApprovalDockHarness({
      activeSessionId: "sess_A",
      items: [itemA],
      onApprove: async () => {
        approveCalls += 1;
        return { ok: true };
      },
      onReject: async () => {
        rejectCalls += 1;
        return { ok: true };
      },
    });

    // Edit draft & collapse in sess_A
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    fireChange(
      findByTestId(h.renderTree(), "approval-dock-edit-textarea"),
      "modified draft"
    );
    fireClick(findByTestId(h.renderTree(), "approval-dock-collapse-btn"));
    assert.equal(h.getState().isCollapsed, true);
    assert.equal(h.getState().editingApprovalId, "appr_a");
    assert.equal(h.getState().draftByApprovalId.appr_a, "modified draft");

    // Switch activeSessionId to sess_B -> all local UI state wiped immediately
    const itemB = makeItem({ approvalId: "appr_b", sessionId: "sess_B" });
    h.updateProps({ activeSessionId: "sess_B", items: [itemB] });
    assert.equal(h.getState().isCollapsed, false);
    assert.equal(h.getState().editingApprovalId, null);
    assert.deepEqual(h.getState().draftByApprovalId, {});
    assert.equal(h.getState().selectedApprovalId, "appr_b");

    // Forged cross-session item (item.sessionId !== activeSessionId) must be blocked
    const forgedItem = makeItem({
      approvalId: "appr_forged",
      sessionId: "sess_STALE",
    });
    h.updateProps({ activeSessionId: "sess_B", items: [forgedItem] });
    const forgedTree = h.renderTree();
    assert.equal(
      findByTestId(forgedTree, "approval-dock-approve-btn")?.props.disabled,
      true
    );
    // Even direct reject click must be blocked by SEC-02 guard
    fireClick(findByTestId(forgedTree, "approval-dock-reject-btn"));
    await h.flushPromises();
    assert.equal(approveCalls, 0);
    assert.equal(rejectCalls, 0);
  });

  it("T-C07: self-heals when an actively edited item disappears via concurrent SSE resolution and advances to next item", () => {
    const resolvedIds: string[] = [];
    const itemA = makeItem({ approvalId: "appr_A", createdAtMs: 1000 });
    const itemB = makeItem({
      approvalId: "appr_B",
      nodeName: "web-02",
      createdAtMs: 2000,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [itemA, itemB],
      onConcurrentResolved: (id) => resolvedIds.push(id),
    });

    // User starts editing item A
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    fireChange(
      findByTestId(h.renderTree(), "approval-dock-edit-textarea"),
      "edited A"
    );
    assert.equal(h.getState().editingApprovalId, "appr_A");

    // Another terminal resolves item A -> SSOT drops A, leaving [B]
    h.updateProps({ items: [itemB] });

    assert.deepEqual(resolvedIds, ["appr_A"]);
    assert.equal(h.getState().editingApprovalId, null);
    assert.equal(h.getState().draftByApprovalId.appr_A, undefined);
    assert.equal(h.getState().selectedApprovalId, "appr_B");

    const tree = h.renderTree();
    assert.ok(extractText(findByTestId(tree, "approval-dock-node-badge")).includes("web-02"));
    assert.ok(extractText(findByTestId(tree, "approval-dock-counter")).includes("1/1"));
  });

  it("T-C08: collapses to 44px capsule with earliest countdown and auto-expands when a new approvalId arrives", () => {
    const nowMs = 1_700_000_000_000;
    const item1 = makeItem({
      approvalId: "appr_1",
      nodeName: "db-prod-01",
      expiresAtMs: nowMs + 272_000, // 04:32
      createdAtMs: 1000,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [item1],
      nowMs,
    });

    // Manually collapse into capsule
    fireClick(findByTestId(h.renderTree(), "approval-dock-collapse-btn"));
    const collapsedHtml = h.renderHtml();
    assert.ok(collapsedHtml.includes('data-collapsed="true"'));
    assert.ok(collapsedHtml.includes("min-h-[44px]"));
    assert.ok(collapsedHtml.includes("1 条命令待审批（db-prod-01）"));
    assert.ok(collapsedHtml.includes("最早剩余 04:32"));

    // New approvalId arrives -> automatically re-expands to alert operator
    const item2 = makeItem({
      approvalId: "appr_2",
      nodeName: "web-01",
      expiresAtMs: nowMs + 90_000,
      createdAtMs: 2000,
    });
    h.updateProps({ items: [item1, item2] });

    const expandedTree = h.renderTree();
    assert.equal(expandedTree?.props["data-collapsed"], "false");
    assert.ok(
      extractText(findByTestId(expandedTree, "approval-dock-counter")).includes(
        "1/2"
      )
    );
  });

  it("T-C09: enforces single read-only InlineApprovalAnchor in stream, bidirectional jump/focus sync, and seamless ToolCallCard + Fork restoration", () => {
    const jumpedCalls: Array<{ anchorMessageId: string; approvalId: string }> = [];
    const focusedIds: string[] = [];

    const nodeMap: Record<string, WorkbenchNode> = {
      node_db01: {
        nodeId: "node_db01",
        name: "db-prod-01",
        status: "online",
        rawStatus: "online",
        connectMode: "direct",
        tags: [],
        nodeContext: "",
        metrics: {},
        colorToken: "purple",
      },
    };

    const pendingCard: ToolCardItem = {
      id: "approval-task_99",
      taskId: "task_99",
      sessionId: "sess_1",
      messageId: "msg_ast_99",
      groupKey: "msg_ast_99",
      nodeId: "node_db01",
      originalCommand: "systemctl reload postgresql",
      finalCommand: "systemctl reload postgresql",
      riskLevel: "L2",
      ruleId: "l2_service",
      riskReason: "服务配置重载",
      triggerType: "pending",
      status: "pending",
      exitCode: null,
      outputText: "",
      truncated: false,
      durationMs: 0,
      createdAt: "2026-12-28T10:00:00.000Z",
      isPendingApproval: true,
    };

    const derived = selectPendingSessionApprovals("sess_1", [pendingCard], {
      nodeById: nodeMap,
    });
    assert.equal(derived.length, 1);

    // 1. Pending state in ToolCallGroup renders read-only InlineApprovalAnchor with ZERO approve/reject/batch buttons
    const pendingGroupHtml = renderToStaticMarkup(
      React.createElement(ToolCallGroup, {
        groupId: "msg_ast_99",
        cards: [pendingCard],
        nodeById: nodeMap,
        highlightedTaskId: null,
        pendingApprovalById: { task_99: derived[0] },
        selectedDockApprovalId: "task_99",
        onFocusApprovalInDock: (id) => focusedIds.push(id),
        onSubmitApproval: async () => {},
        onCancelTask: async () => {},
      })
    );

    assert.ok(pendingGroupHtml.includes('data-testid="inline-approval-anchor-task_99"'));
    assert.ok(pendingGroupHtml.includes("等待审批 · 请在输入框上方处理"));
    assert.equal(pendingGroupHtml.includes('data-testid="approve-btn-task_99"'), false);
    assert.equal(pendingGroupHtml.includes('data-testid="reject-btn-task_99"'), false);
    assert.equal(pendingGroupHtml.includes('data-testid="edit-cmd-btn-task_99"'), false);
    assert.equal(pendingGroupHtml.includes("全部批准"), false);

    // 2. Clicking InlineApprovalAnchor focuses & un-collapses ApprovalDock to that item
    const anchorTree = InlineApprovalAnchor({
      item: derived[0],
      isSelectedInDock: false,
      isHighlighted: false,
      onFocusInDock: (id) => focusedIds.push(id),
    }) as AnyElement;
    fireClick(findByTestId(anchorTree, "inline-approval-anchor-btn-task_99"));
    assert.deepEqual(focusedIds, ["task_99"]);

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: derived,
      onJumpToAnchor: (anchorMessageId, approvalId) =>
        jumpedCalls.push({ anchorMessageId, approvalId }),
    });
    fireClick(findByTestId(h.renderTree(), "approval-dock-collapse-btn"));
    assert.equal(h.getState().isCollapsed, true);

    h.updateProps({
      externalFocusRequest: { approvalId: "task_99", nonce: 1 },
    });
    assert.equal(h.getState().isCollapsed, false);
    assert.equal(h.getState().selectedApprovalId, "task_99");

    // 3. Clicking "定位" in ApprovalDock invokes onJumpToAnchor(anchorMessageId, approvalId)
    fireClick(findByTestId(h.renderTree(), "approval-dock-jump-btn"));
    assert.deepEqual(jumpedCalls, [
      { anchorMessageId: "msg_ast_99", approvalId: "task_99" },
    ]);

    // 4. Transitioning to completed/rejected empties SSOT dock and restores standard ToolCallCard + Fork button
    const completedCard: ToolCardItem = {
      ...pendingCard,
      status: "success",
      exitCode: 0,
      triggerType: "approved",
      durationMs: 420,
      isPendingApproval: false,
    };
    const afterDerived = selectPendingSessionApprovals("sess_1", [completedCard], {
      nodeById: nodeMap,
    });
    assert.equal(afterDerived.length, 0);

    h.updateProps({ items: afterDerived });
    assert.equal(h.renderTree(), null);

    const completedGroupHtml = renderToStaticMarkup(
      React.createElement(ToolCallGroup, {
        groupId: "msg_ast_99",
        cards: [completedCard],
        nodeById: nodeMap,
        highlightedTaskId: null,
        pendingApprovalById: {},
        selectedDockApprovalId: null,
        onFocusApprovalInDock: () => {},
        onSubmitApproval: async () => {},
        onCancelTask: async () => {},
        forkBoundaryMessageId: "msg_tool_close_99",
        forkMessageCount: 6,
        onRequestFork: () => {},
      })
    );

    assert.ok(completedGroupHtml.includes('data-testid="tool-card-task_99"'));
    assert.ok(completedGroupHtml.includes("Exit 0"));
    assert.equal(
      completedGroupHtml.includes('data-testid="inline-approval-anchor-task_99"'),
      false
    );
    // Phase 3B Fork button intact!
    assert.ok(
      completedGroupHtml.includes('data-testid="fork-tool-group-btn-msg_ast_99"')
    );
  });

  it("enforces L3 mandatory risk confirmation checkbox alongside SEC-05 (no batch approve)", async () => {
    let approveCalls = 0;
    const l3Item = makeItem({
      approvalId: "appr_l3",
      riskLevel: "L3",
      command: "rm -rf /var/lib/postgresql/16/main/pg_wal/*",
      matchedRules: ["l3_destructive_rm"],
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [l3Item],
      onApprove: async () => {
        approveCalls += 1;
        return { ok: true };
      },
    });

    // Approve button must be disabled before L3 checkbox is checked
    let tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      true
    );
    fireClick(findByTestId(tree, "approval-dock-approve-btn"));
    assert.equal(approveCalls, 0);

    // Check L3 risk confirmation checkbox -> approve unlocks
    const checkbox = findByTestId(tree, "approval-dock-l3-confirm-checkbox");
    assert.ok(checkbox);
    const onChange = checkbox.props.onChange as (e: {
      target: { checked: boolean };
    }) => void;
    onChange({ target: { checked: true } });

    tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      false
    );
    fireClick(findByTestId(tree, "approval-dock-approve-btn"));
    await h.flushPromises();
    assert.equal(approveCalls, 1);

    // SEC-05: No batch approve button exists even with multiple L2/L3 items
    const multiHtml = renderToStaticMarkup(
      React.createElement(ApprovalDock, {
        activeSessionId: "sess_1",
        items: [
          makeItem({ approvalId: "l2_1", riskLevel: "L2" }),
          makeItem({ approvalId: "l2_2", riskLevel: "L2" }),
          l3Item,
        ],
        submittingIds: new Set<string>(),
        onJumpToAnchor: () => {},
        onApprove: async () => ({ ok: true }),
        onApproveModified: async () => ({ ok: true }),
        onReject: async () => ({ ok: true }),
      })
    );
    assert.equal(multiHtml.includes("全部批准"), false);
    assert.equal(multiHtml.includes("Approve All"), false);
  });

  it("self-submit race regression: early SSE removal during self-submit or right after lock release never triggers concurrent-resolved toast, while external removal does", async () => {
    const concurrentToastIds: string[] = [];
    let resolveModify!: (res: ApprovalActionResult) => void;
    let resolveApprove!: (res: ApprovalActionResult) => void;

    const itemA = makeItem({
      approvalId: "appr_self_edit",
      command: "systemctl reload nginx",
      createdAtMs: 1000,
    });
    const itemB = makeItem({
      approvalId: "appr_self_approve",
      command: "nginx -t",
      createdAtMs: 2000,
    });
    const itemC = makeItem({
      approvalId: "appr_external_selected",
      command: "systemctl restart redis",
      createdAtMs: 3000,
    });
    const itemD = makeItem({
      approvalId: "appr_external_edited",
      command: "systemctl restart postgres",
      createdAtMs: 4000,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [itemA, itemB, itemC, itemD],
      onApproveModified: () =>
        new Promise<ApprovalActionResult>((resolve) => {
          resolveModify = resolve;
        }),
      onApprove: () =>
        new Promise<ApprovalActionResult>((resolve) => {
          resolveApprove = resolve;
        }),
      onConcurrentResolved: (id) => concurrentToastIds.push(id),
    });

    // Case 1: Current tab edits itemA and submits; SSE removes itemA BEFORE HTTP resolves
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    fireChange(
      findByTestId(h.renderTree(), "approval-dock-edit-textarea"),
      "nginx -t && systemctl reload nginx"
    );
    fireClick(
      findByTestId(h.renderTree(), "approval-dock-approve-modified-btn")
    );
    // SSE arrives early while HTTP is still in-flight
    h.updateProps({ items: [itemB, itemC, itemD] });
    assert.deepEqual(concurrentToastIds, []);
    assert.equal(h.getState().editingApprovalId, null);
    assert.equal(h.getState().draftByApprovalId.appr_self_edit, undefined);
    assert.equal(h.getState().selectedApprovalId, "appr_self_approve");

    resolveModify({ ok: true });
    await h.flushPromises();
    assert.deepEqual(concurrentToastIds, []);

    // Case 2: Current tab approves itemB; HTTP resolves and releases lock BEFORE SSE removes itemB
    fireClick(findByTestId(h.renderTree(), "approval-dock-approve-btn"));
    resolveApprove({ ok: true });
    await h.flushPromises();
    // Now SSE removes itemB after lock was already released -> covered by selfResolvedIds
    h.updateProps({ items: [itemC, itemD] });
    assert.deepEqual(concurrentToastIds, []);
    assert.equal(h.getState().selectedApprovalId, "appr_external_selected");

    // Case 3: External terminal resolves currently selected (non-editing) itemC -> MUST trigger sync toast
    h.updateProps({ items: [itemD] });
    assert.deepEqual(concurrentToastIds, ["appr_external_selected"]);
    assert.equal(h.getState().selectedApprovalId, "appr_external_edited");

    // Case 4: User starts editing last itemD, external terminal resolves itemD -> exits edit, clears draft, triggers sync toast
    fireClick(findByTestId(h.renderTree(), "approval-dock-edit-btn"));
    fireChange(
      findByTestId(h.renderTree(), "approval-dock-edit-textarea"),
      "systemctl reload postgres"
    );
    h.updateProps({ items: [] });
    assert.deepEqual(concurrentToastIds, [
      "appr_external_selected",
      "appr_external_edited",
    ]);
    assert.equal(h.getState().editingApprovalId, null);
    assert.equal(h.getState().draftByApprovalId.appr_external_edited, undefined);
    assert.equal(h.renderTree(), null);
  });

  it("SEC-01 horizontal spoofing regression: blocks 180-char single-line & whitespace-padded payloads until expanded into forced-wrap scrollable view", async () => {
    const approvedIds: string[] = [];

    // Sample 1: 180-char single-line command with dangerous tail
    const tail = " && rm -rf /tmp/data";
    const longSingleLine = `echo ${"x".repeat(180 - 5 - tail.length)}${tail}`;
    assert.equal(longSingleLine.length, 180);

    // Sample 2: single-line heavy whitespace padding hiding dangerous tail
    const paddedSingleLine = `ls -la${" ".repeat(120)}&& rm -rf /tmp/data`;

    const longItem = makeItem({
      approvalId: "appr_long_180",
      command: longSingleLine,
      createdAtMs: 1000,
    });
    const paddedItem = makeItem({
      approvalId: "appr_space_pad",
      command: paddedSingleLine,
      createdAtMs: 2000,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [longItem, paddedItem],
      onApprove: async (item) => {
        approvedIds.push(item.approvalId);
        return { ok: true };
      },
    });

    // --- Sample 1: 180-char single-line ---
    let tree = h.renderTree();
    let expandBtn = findByTestId(tree, "approval-dock-expand-full-cmd-btn");
    assert.ok(expandBtn);
    assert.equal(expandBtn.props["data-truncation-reason"], "long_line");
    assert.ok(extractText(expandBtn).includes("180"));
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      true
    );
    fireClick(findByTestId(tree, "approval-dock-approve-btn"));
    assert.deepEqual(approvedIds, []);

    // Expand full command -> switches to whitespace-pre-wrap break-all + vertical scroll & unlocks approve
    fireClick(expandBtn);
    tree = h.renderTree();
    const viewport1 = findByTestId(tree, "approval-dock-command-viewport");
    const pre1 = findByTestId(tree, "approval-dock-command-pre");
    assert.equal(viewport1?.props["data-wrapped"], "true");
    assert.ok(String(viewport1?.props.className).includes("overflow-y-auto"));
    assert.ok(String(pre1?.props.className).includes("whitespace-pre-wrap"));
    assert.ok(String(pre1?.props.className).includes("break-all"));
    assert.ok(extractText(pre1).includes("rm -rf /tmp/data"));
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      false
    );

    fireClick(findByTestId(tree, "approval-dock-approve-btn"));
    await h.flushPromises();
    assert.deepEqual(approvedIds, ["appr_long_180"]);

    // --- Sample 2: single-line 120-space padding ---
    fireClick(findByTestId(h.renderTree(), "approval-dock-next-btn"));
    tree = h.renderTree();
    expandBtn = findByTestId(tree, "approval-dock-expand-full-cmd-btn");
    assert.ok(expandBtn);
    assert.equal(expandBtn.props["data-truncation-reason"], "long_line");
    assert.ok(extractText(expandBtn).includes("空白填充"));
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      true
    );

    fireClick(expandBtn);
    tree = h.renderTree();
    const viewport2 = findByTestId(tree, "approval-dock-command-viewport");
    const pre2 = findByTestId(tree, "approval-dock-command-pre");
    assert.equal(viewport2?.props["data-wrapped"], "true");
    assert.ok(String(viewport2?.props.className).includes("overflow-y-auto"));
    assert.ok(String(pre2?.props.className).includes("whitespace-pre-wrap"));
    assert.ok(String(pre2?.props.className).includes("break-all"));
    assert.ok(extractText(pre2).includes("rm -rf /tmp/data"));
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      false
    );

    fireClick(findByTestId(tree, "approval-dock-approve-btn"));
    await h.flushPromises();
    assert.deepEqual(approvedIds, ["appr_long_180", "appr_space_pad"]);
  });

  it("L3 isolation regression: isolates confirm_high_risk per approvalId across queued L3 items and resets confirmation after editing L3 command", async () => {
    const modifiedSubmissions: Array<{ id: string; cmd: string }> = [];
    const l3First = makeItem({
      approvalId: "l3_item_1",
      riskLevel: "L3",
      nodeName: "db-prod-01",
      command: "rm -rf /var/lib/postgresql/old-wal",
      matchedRules: ["l3_destructive_rm"],
      createdAtMs: 1000,
    });
    const l3Second = makeItem({
      approvalId: "l3_item_2",
      riskLevel: "L3",
      nodeName: "db-prod-02",
      command: "dd if=/dev/zero of=/dev/sdb bs=1M count=10",
      matchedRules: ["l3_disk_overwrite"],
      createdAtMs: 2000,
    });

    const h = createApprovalDockHarness({
      activeSessionId: "sess_1",
      items: [l3First, l3Second],
      onApproveModified: async (item, cmd) => {
        modifiedSubmissions.push({ id: item.approvalId, cmd });
        return { ok: true };
      },
    });

    const toggleCheckbox = (tree: AnyElement | null, checked: boolean) => {
      const cb = findByTestId(tree, "approval-dock-l3-confirm-checkbox");
      assert.ok(cb);
      const onChange = cb.props.onChange as (e: {
        target: { checked: boolean };
      }) => void;
      onChange({ target: { checked } });
    };

    // 1. Check L3 confirmation on item 1 -> item 1 unlocks
    let tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-l3-confirm-checkbox")?.props.checked,
      false
    );
    toggleCheckbox(tree, true);
    tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-l3-confirm-checkbox")?.props.checked,
      true
    );
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      false
    );

    // 2. Switch to item 2 -> item 2 MUST default to unchecked & disabled
    fireClick(findByTestId(tree, "approval-dock-next-btn"));
    tree = h.renderTree();
    assert.equal(tree?.props["data-active-approval-id"], "l3_item_2");
    assert.equal(
      findByTestId(tree, "approval-dock-l3-confirm-checkbox")?.props.checked,
      false
    );
    assert.equal(
      findByTestId(tree, "approval-dock-approve-btn")?.props.disabled,
      true
    );

    // 3. Switch back to item 1, enter edit mode, modify command -> L3 confirmation MUST reset to false
    fireClick(findByTestId(tree, "approval-dock-prev-btn"));
    tree = h.renderTree();
    assert.equal(tree?.props["data-active-approval-id"], "l3_item_1");
    assert.equal(
      findByTestId(tree, "approval-dock-l3-confirm-checkbox")?.props.checked,
      true
    );

    fireClick(findByTestId(tree, "approval-dock-edit-btn"));
    fireChange(
      findByTestId(h.renderTree(), "approval-dock-edit-textarea"),
      "rm -rf /var/lib/postgresql/old-wal-backup"
    );

    tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-l3-confirm-checkbox")?.props.checked,
      false
    );
    assert.equal(
      findByTestId(tree, "approval-dock-approve-modified-btn")?.props.disabled,
      true
    );
    fireClick(findByTestId(tree, "approval-dock-approve-modified-btn"));
    assert.deepEqual(modifiedSubmissions, []);

    // 4. Re-confirming L3 checkbox unlocks "修改并批准" and submits modified command
    toggleCheckbox(tree, true);
    tree = h.renderTree();
    assert.equal(
      findByTestId(tree, "approval-dock-approve-modified-btn")?.props.disabled,
      false
    );
    fireClick(findByTestId(tree, "approval-dock-approve-modified-btn"));
    await h.flushPromises();
    assert.deepEqual(modifiedSubmissions, [
      {
        id: "l3_item_1",
        cmd: "rm -rf /var/lib/postgresql/old-wal-backup",
      },
    ]);

    // 5. Removing item 1 from queue prunes its L3 confirmation key cleanly
    h.updateProps({ items: [l3Second] });
    assert.equal(h.getState().l3ConfirmedIds.l3_item_1, undefined);

    // 6. Confirming item 2 then switching session wipes l3ConfirmedIds completely
    toggleCheckbox(h.renderTree(), true);
    assert.equal(h.getState().l3ConfirmedIds.l3_item_2, true);
    h.updateProps({ activeSessionId: "sess_2", items: [] });
    assert.deepEqual(h.getState().l3ConfirmedIds, {});
  });
});
