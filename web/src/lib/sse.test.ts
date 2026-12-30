import assert from "node:assert/strict";
import { afterEach, describe, it } from "node:test";
import { APISSEClient, ALL_SSE_EVENT_TYPES, type APISSEEventEnvelope } from "./sse.ts";

class MockEventSource {
  static instances: MockEventSource[] = [];

  readonly url: string;
  readonly options?: EventSourceInit;
  closed = false;
  onopen: ((this: EventSource, ev: Event) => unknown) | null = null;
  onerror: ((this: EventSource, ev: Event) => unknown) | null = null;
  private listeners = new Map<string, Array<(ev: Event) => void>>();

  constructor(url: string | URL, init?: EventSourceInit) {
    this.url = String(url);
    this.options = init;
    MockEventSource.instances.push(this);
  }

  addEventListener(type: string, listener: (ev: Event) => void): void {
    const arr = this.listeners.get(type) ?? [];
    arr.push(listener);
    this.listeners.set(type, arr);
  }

  removeEventListener(type: string, listener: (ev: Event) => void): void {
    const arr = this.listeners.get(type);
    if (!arr) return;
    this.listeners.set(
      type,
      arr.filter((fn) => fn !== listener)
    );
  }

  close(): void {
    this.closed = true;
  }

  emitOpen(): void {
    this.onopen?.call(this as unknown as EventSource, new Event("open"));
  }

  emitError(): void {
    this.onerror?.call(this as unknown as EventSource, new Event("error"));
  }

  emitEvent(type: string, data: unknown, lastEventId = ""): void {
    const arr = this.listeners.get(type) ?? [];
    const ev = {
      type,
      data: typeof data === "string" ? data : JSON.stringify(data),
      lastEventId,
    } as unknown as MessageEvent<string>;
    for (const fn of arr) {
      fn(ev);
    }
  }
}

const origEventSource = (globalThis as Record<string, unknown>).EventSource;

function installMockEventSource(): void {
  MockEventSource.instances = [];
  (globalThis as Record<string, unknown>).EventSource = MockEventSource;
}

afterEach(() => {
  MockEventSource.instances = [];
  if (origEventSource === undefined) {
    delete (globalThis as Record<string, unknown>).EventSource;
  } else {
    (globalThis as Record<string, unknown>).EventSource = origEventSource;
  }
});

describe("APISSEClient BUG-02 switchSession & resync_required", () => {
  it("destroys old EventSource and reconnects with new session_id URL on switchSession", () => {
    installMockEventSource();
    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });

    client.connect(null);
    assert.equal(MockEventSource.instances.length, 1);
    assert.equal(MockEventSource.instances[0].url, "/api/v1/events");
    MockEventSource.instances[0].emitOpen();

    // Switching from global stream to session A MUST close old source and open ?session_id=sess_A
    client.switchSession("sess_A");
    assert.equal(MockEventSource.instances[0].closed, true);
    assert.equal(
      MockEventSource.instances.length,
      2,
      "BUG-02: switchSession returned early without creating a new EventSource"
    );
    assert.equal(MockEventSource.instances[1].url, "/api/v1/events?session_id=sess_A");
    MockEventSource.instances[1].emitOpen();

    // Switching from session A to session B MUST close A's source and open ?session_id=sess_B
    client.switchSession("sess_B");
    assert.equal(MockEventSource.instances[1].closed, true);
    assert.equal(MockEventSource.instances.length, 3);
    assert.equal(MockEventSource.instances[2].url, "/api/v1/events?session_id=sess_B");

    // Stale events emitted on old EventSource MUST be ignored due to bumped generation
    MockEventSource.instances[1].emitEvent("approval_required", {
      session_id: "sess_A",
      task_id: "stale_task",
    });
    assert.equal(events.length, 0);

    client.close();
  });

  it("clears pending reconnect timer when switching sessions during backoff", async () => {
    installMockEventSource();
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      backoffScheduleMs: [50],
      jitterRatio: 0,
    });

    client.connect("sess_A");
    assert.equal(MockEventSource.instances.length, 1);
    MockEventSource.instances[0].emitError();
    assert.equal(client.getStatus(), "reconnecting");

    // Switch session while reconnect timer is pending
    client.switchSession("sess_B");
    assert.equal(MockEventSource.instances.length, 2);
    assert.equal(MockEventSource.instances[1].url, "/api/v1/events?session_id=sess_B");

    // Wait longer than the old backoff timer; no stale reconnect should fire
    await new Promise((r) => setTimeout(r, 80));
    assert.equal(MockEventSource.instances.length, 2);
    client.close();
  });

  it("registers and dispatches resync_required SSE event", () => {
    installMockEventSource();
    assert.ok(
      (ALL_SSE_EVENT_TYPES as readonly string[]).includes("resync_required"),
      "resync_required must be registered in ALL_SSE_EVENT_TYPES"
    );

    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });
    client.connect("sess_A");
    MockEventSource.instances[0].emitEvent("resync_required", {
      reason: "queue_overflow",
      server_time: "2026-12-22T10:00:00Z",
    });
    assert.equal(events.length, 1);
    assert.equal(events[0].type, "resync_required");
    client.close();
  });

  it("registers and dispatches external_approval.changed SSE event", () => {
    installMockEventSource();
    assert.ok(
      (ALL_SSE_EVENT_TYPES as readonly string[]).includes(
        "external_approval.changed"
      ),
      "external_approval.changed must be registered in ALL_SSE_EVENT_TYPES"
    );

    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });
    client.connect(null);
    MockEventSource.instances[0].emitEvent(
      "external_approval.changed",
      {
        pending_count: 3,
        exec_id: "ext_abc123",
        server_time: "2026-12-23T12:00:00Z",
      },
      "42"
    );
    assert.equal(events.length, 1);
    assert.equal(events[0].type, "external_approval.changed");
    assert.deepEqual(events[0].payload, {
      pending_count: 3,
      exec_id: "ext_abc123",
      server_time: "2026-12-23T12:00:00Z",
    });
    client.close();
  });

  it("registers and dispatches tool_result SSE event for load_skill", () => {
    installMockEventSource();
    assert.ok(
      (ALL_SSE_EVENT_TYPES as readonly string[]).includes("tool_result"),
      "tool_result must be registered in ALL_SSE_EVENT_TYPES"
    );

    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });
    client.connect("sess_skill");
    MockEventSource.instances[0].emitEvent("tool_result", {
      session_id: "sess_skill",
      message_id: "msg_a1",
      tool_call_id: "call_1",
      tool_name: "load_skill",
      slug: "linux-high-load-oom",
      name: "Linux 高负载与 OOM 排查",
      already_loaded: false,
      status: "loaded",
      content: "# SOP",
    });
    assert.equal(events.length, 1);
    assert.equal(events[0].type, "tool_result");
    client.close();
  });

  it("registers and dispatches subagent.progress SSE event", () => {
    installMockEventSource();
    assert.ok(
      (ALL_SSE_EVENT_TYPES as readonly string[]).includes("subagent.progress"),
      "subagent.progress must be registered in ALL_SSE_EVENT_TYPES"
    );

    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });
    client.connect("sess_sub");
    MockEventSource.instances[0].emitEvent("subagent.progress", {
      session_id: "sess_sub",
      tool_call_id: "call_sub_1",
      triage_id: "trg_sub_1",
      status: "running",
      steps_used: 2,
      max_steps: 6,
      exec_count: 3,
      latest_node_id: "node_1",
      latest_command: "ss -tulpn",
      duration_ms: 1500,
    });
    assert.equal(events.length, 1);
    assert.equal(events[0].type, "subagent.progress");
    client.close();
  });

  it("advances lastEventId strictly monotonically and ignores older/smaller numeric IDs (R-10)", async () => {
    installMockEventSource();
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      backoffScheduleMs: [20],
      jitterRatio: 0,
    });

    client.connect("sess_R10");
    assert.equal(MockEventSource.instances.length, 1);
    const first = MockEventSource.instances[0];
    first.emitOpen();

    // Advance cursor to 12.
    first.emitEvent("assistant_delta", { session_id: "sess_R10" }, "12");
    // Out-of-order / older ID 5 and control frame ID 0 MUST NOT rewind cursor!
    first.emitEvent("connected", { pending_approvals_count: 0 }, "0");
    first.emitEvent("assistant_delta", { session_id: "sess_R10" }, "5");

    // Force reconnect and verify last_event_id=12 is sent (computeReconnectDelay clamps min delay to 250ms).
    first.emitError();
    await new Promise((r) => setTimeout(r, 320));
    assert.equal(MockEventSource.instances.length, 2);
    assert.equal(
      MockEventSource.instances[1].url,
      "/api/v1/events?session_id=sess_R10&last_event_id=12"
    );

    client.close();
  });

  it("registers and dispatches approval_reviewing and Smart Auto Mode extension payloads", () => {
    installMockEventSource();
    assert.ok(
      (ALL_SSE_EVENT_TYPES as readonly string[]).includes("approval_reviewing"),
      "approval_reviewing must be registered in ALL_SSE_EVENT_TYPES"
    );

    const events: APISSEEventEnvelope[] = [];
    const client = new APISSEClient({
      endpoint: "/api/v1/events",
      onEvent: (ev) => events.push(ev),
    });
    client.connect("sess_smart");

    MockEventSource.instances[0].emitEvent("approval_reviewing", {
      session_id: "sess_smart",
      task_id: "task_1",
      tool_call_id: "call_1",
      node_id: "node_1",
      command: "curl -sS http://127.0.0.1:8080/health",
      auto_mode_level: "smart_readonly",
      review_model: "gpt-4o-mini",
      timestamp: "2026-12-30T10:00:00Z",
    });

    MockEventSource.instances[0].emitEvent("auto_mode_changed", {
      session_id: "sess_smart",
      enabled: true,
      auto_mode_until: "2026-12-30T10:15:00Z",
      auto_mode_level: "smart_ops",
      server_time: "2026-12-30T10:00:00Z",
      timestamp: "2026-12-30T10:00:00Z",
    });

    MockEventSource.instances[0].emitEvent("approval_resolved", {
      session_id: "sess_smart",
      task_id: "task_1",
      trigger_type: "auto_mode_llm_review",
      review_source: "llm_reviewer",
      review_decision: "allow",
      review_model: "gpt-4o-mini",
      review_reason: "只读健康探测无副作用",
      review_latency_ms: 420,
    });

    assert.equal(events.length, 3);
    assert.equal(events[0].type, "approval_reviewing");
    assert.equal(
      (events[0].payload as Record<string, unknown>).review_model,
      "gpt-4o-mini"
    );
    assert.equal(events[1].type, "auto_mode_changed");
    assert.equal(
      (events[1].payload as Record<string, unknown>).auto_mode_level,
      "smart_ops"
    );
    assert.equal(
      (events[1].payload as Record<string, unknown>).server_time,
      "2026-12-30T10:00:00Z"
    );
    assert.equal(events[2].type, "approval_resolved");
    assert.equal(
      (events[2].payload as Record<string, unknown>).trigger_type,
      "auto_mode_llm_review"
    );
    assert.equal(
      (events[2].payload as Record<string, unknown>).review_latency_ms,
      420
    );

    client.close();
  });
});
