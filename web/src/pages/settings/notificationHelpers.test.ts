import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  createEditNotificationChannelDraft,
  createInitialNotificationChannelDraft,
  formatNotificationAPIError,
  getNotificationChannelTypeMeta,
  getNotificationDeliveryStatusMeta,
  getNotificationEventMeta,
  NOTIFICATION_CHANNEL_TYPE_OPTIONS,
  parseAllowedPrivateCIDRsString,
  validateNotificationChannelForm,
} from "./notificationHelpers.ts";

describe("notificationHelpers channel metadata & delivery semantics", () => {
  it("exposes all 5 built-in channel types with accurate field flags", () => {
    assert.deepEqual(
      NOTIFICATION_CHANNEL_TYPE_OPTIONS.map((o) => o.type),
      ["generic_webhook", "bark", "feishu", "dingtalk", "telegram"]
    );
    assert.equal(
      getNotificationChannelTypeMeta("generic_webhook").supportsSecret,
      true
    );
    assert.equal(getNotificationChannelTypeMeta("feishu").supportsSecret, true);
    assert.equal(
      getNotificationChannelTypeMeta("dingtalk").supportsSecret,
      true
    );
    assert.equal(getNotificationChannelTypeMeta("bark").supportsGroup, true);
    assert.equal(
      getNotificationChannelTypeMeta("telegram").requiresChatId,
      true
    );
  });

  it("maps delivery statuses and event types to four-color security semantics", () => {
    assert.equal(getNotificationDeliveryStatusMeta("success").tone, "emerald");
    assert.equal(getNotificationDeliveryStatusMeta("failed").tone, "rose");
    assert.equal(getNotificationDeliveryStatusMeta("suppressed").tone, "slate");

    assert.equal(
      getNotificationEventMeta("external_approval.pending").tone,
      "amber"
    );
    assert.equal(getNotificationEventMeta("cron_triage.alert").tone, "rose");
    assert.equal(getNotificationEventMeta("node.status_alert").tone, "blue");
    assert.equal(getNotificationEventMeta("test.ping").tone, "slate");
  });
});

describe("notificationHelpers form validation & credential safety", () => {
  it("validates create payloads for generic_webhook, bark, and telegram", () => {
    const base = createInitialNotificationChannelDraft();

    // Generic webhook with HMAC secret and private CIDR allowlist
    const webhookRes = validateNotificationChannelForm(
      {
        ...base,
        name: "Ops Webhook",
        channelType: "generic_webhook",
        target: "https://hooks.example.com/apis",
        secret: "s3cr3t-hmac",
        allowedPrivateCidrs: "10.0.0.0/8; 192.168.1.0/24\n10.0.0.0/8",
        debounceSec: 300,
      },
      "create"
    );
    assert.equal(webhookRes.ok, true);
    if (webhookRes.ok) {
      assert.equal(webhookRes.payload.name, "Ops Webhook");
      assert.equal(webhookRes.payload.target, "https://hooks.example.com/apis");
      assert.equal(webhookRes.payload.secret, "s3cr3t-hmac");
      assert.equal(
        webhookRes.payload.allowed_private_cidrs,
        "10.0.0.0/8,192.168.1.0/24"
      );
      assert.equal(webhookRes.payload.debounce_sec, 300);
    }

    // Rejects userinfo in URL
    const userinfoRes = validateNotificationChannelForm(
      {
        ...base,
        name: "Bad URL",
        target: "https://user:pass@hooks.example.com/apis",
      },
      "create"
    );
    assert.equal(userinfoRes.ok, false);

    // Telegram requires chat_id and accepts bare bot token
    const tgMissingChat = validateNotificationChannelForm(
      {
        ...base,
        name: "TG Bot",
        channelType: "telegram",
        target: "123456:AAH-token",
        chatId: "",
      },
      "create"
    );
    assert.equal(tgMissingChat.ok, false);

    const tgValid = validateNotificationChannelForm(
      {
        ...base,
        name: "TG Bot",
        channelType: "telegram",
        target: "123456:AAH-token",
        chatId: "-100123456",
      },
      "create"
    );
    assert.equal(tgValid.ok, true);
    if (tgValid.ok) {
      assert.deepEqual(tgValid.payload.extra_config, { chat_id: "-100123456" });
    }

    // Bark group in extra_config
    const barkValid = validateNotificationChannelForm(
      {
        ...base,
        name: "My iPhone",
        channelType: "bark",
        target: "https://api.day.app/device_key_123",
        group: "APIS-Prod",
      },
      "create"
    );
    assert.equal(barkValid.ok, true);
    if (barkValid.ok) {
      assert.deepEqual(barkValid.payload.extra_config, { group: "APIS-Prod" });
    }
  });

  it("never pre-fills target_masked on edit and strictly omits enabled/blank credentials in PUT payload", () => {
    const existing = {
      id: "nch_01",
      name: "飞书值班群",
      channel_type: "feishu" as const,
      target_masked: "https://open.feishu.cn/open-apis/bot/v2/hook/***abcd",
      has_secret: true,
      extra_config: {},
      events: ["external_approval.pending", "cron_triage.alert"],
      allowed_private_cidrs: "",
      debounce_sec: 300,
      enabled: false,
      created_at: "2026-12-25T00:00:00Z",
      updated_at: "2026-12-25T00:00:00Z",
    };

    const editDraft = createEditNotificationChannelDraft(existing);
    assert.equal(editDraft.target, "", "edit draft MUST NOT pre-fill target_masked");
    assert.equal(editDraft.secret, "", "edit draft MUST NOT pre-fill secret");

    const res = validateNotificationChannelForm(
      { ...editDraft, name: "飞书告警群-已更新" },
      "edit"
    );
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.equal(
        "enabled" in res.payload,
        false,
        "PUT update MUST NOT send enabled field"
      );
      assert.equal(
        "target" in res.payload,
        false,
        "blank target MUST be omitted to preserve encrypted target"
      );
      assert.equal(
        "secret" in res.payload,
        false,
        "blank secret MUST be omitted to preserve encrypted secret"
      );
      assert.equal(res.payload.name, "飞书告警群-已更新");
    }

    // Explicit clear_secret when user checks clearSecret
    const clearRes = validateNotificationChannelForm(
      { ...editDraft, clearSecret: true },
      "edit"
    );
    assert.equal(clearRes.ok, true);
    if (clearRes.ok) {
      assert.equal(
        (clearRes.payload as { clear_secret?: boolean }).clear_secret,
        true
      );
      assert.equal("secret" in clearRes.payload, false);
    }
  });

  it("validates CIDR allowlist strings, debounce bounds, short secrets, type-change target requirement, and SSRF error localization", () => {
    assert.equal(parseAllowedPrivateCIDRsString("192.168.1.1").ok, false);
    assert.equal(parseAllowedPrivateCIDRsString("0.0.0.0/0").ok, false);
    assert.equal(parseAllowedPrivateCIDRsString("::/0").ok, false);
    assert.deepEqual(
      parseAllowedPrivateCIDRsString("100.64.0.0/10, 10.0.0.0/8"),
      {
        ok: true,
        normalized: "100.64.0.0/10,10.0.0.0/8",
        cidrs: ["100.64.0.0/10", "10.0.0.0/8"],
      }
    );

    const base = createInitialNotificationChannelDraft();
    const badDebounce = validateNotificationChannelForm(
      {
        ...base,
        name: "Test",
        target: "https://hooks.example.com/ok",
        debounceSec: 30,
      },
      "create"
    );
    assert.equal(badDebounce.ok, false);

    // M-02: debounce_sec=0 is strictly disallowed.
    const zeroDebounce = validateNotificationChannelForm(
      {
        ...base,
        name: "Test",
        target: "https://hooks.example.com/ok",
        debounceSec: 0,
      },
      "create"
    );
    assert.equal(zeroDebounce.ok, false);

    // L-02: signing_secret < 8 bytes is rejected.
    const shortSecret = validateNotificationChannelForm(
      {
        ...base,
        name: "Test",
        target: "https://hooks.example.com/ok",
        secret: "short77",
      },
      "create"
    );
    assert.equal(shortSecret.ok, false);

    // L-07: changing channel_type during edit requires a new non-empty target.
    const changeTypeNoTarget = validateNotificationChannelForm(
      {
        ...base,
        name: "Switched",
        channelType: "bark",
        target: "",
      },
      "edit",
      "generic_webhook"
    );
    assert.equal(changeTypeNoTarget.ok, false);

    const ssrfMsg = formatNotificationAPIError({
      code: "NOTIFICATION_SSRF_BLOCKED",
      message: "blocked",
    });
    assert.ok(ssrfMsg.includes("SSRF"));
    assert.ok(ssrfMsg.includes("169.254.0.0/16"));
  });
});
