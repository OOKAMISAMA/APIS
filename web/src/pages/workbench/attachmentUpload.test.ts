import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  classifyAttachmentFile,
  countTextLines,
  createPastedLogFile,
  extractFileExtension,
  formatLogEncodingBadge,
  formatPastedLogFilename,
  getAttachmentFileAccept,
  isLogAttachment,
  LOG_FILE_ACCEPT,
  MAX_LOG_FILE_BYTES,
  PASTE_TO_FILE_CHAR_THRESHOLD,
  PASTE_TO_FILE_LINE_THRESHOLD,
  shouldConvertPasteToLogFile,
  UNIFIED_ATTACHMENT_ACCEPT,
} from "./attachmentUpload.ts";

describe("workbench attachmentUpload — file classification", () => {
  it("classifies static PNG/JPEG/WebP as image and rejects SVG/GIF", () => {
    assert.deepEqual(
      classifyAttachmentFile({
        name: "error.png",
        type: "image/png",
        size: 120_000,
      }),
      { kind: "image", mimeType: "image/png" }
    );
    assert.deepEqual(
      classifyAttachmentFile({
        name: "screen.JPG",
        type: "",
        size: 50_000,
      }),
      { kind: "image", mimeType: "image/jpeg" }
    );
    assert.deepEqual(
      classifyAttachmentFile({
        name: "dash.webp",
        type: "image/webp",
        size: 80_000,
      }),
      { kind: "image", mimeType: "image/webp" }
    );

    const svgRes = classifyAttachmentFile({
      name: "payload.svg",
      type: "image/svg+xml",
      size: 2048,
    });
    assert.equal(svgRes.kind, "rejected");
    if (svgRes.kind === "rejected") {
      assert.equal(svgRes.code, "unsupported_image");
      assert.match(svgRes.reason, /SVG/);
    }

    const gifRes = classifyAttachmentFile({
      name: "anim.gif",
      type: "image/gif",
      size: 4096,
    });
    assert.equal(gifRes.kind, "rejected");
    if (gifRes.kind === "rejected") {
      assert.equal(gifRes.code, "unsupported_image");
      assert.match(gifRes.reason, /GIF/);
    }
  });

  it("accepts common log/config extensions and extensionless Linux ops logs", () => {
    const allowedLogs = [
      { name: "alert_orcl.log", type: "", size: 1024 },
      { name: "nginx.conf", type: "application/octet-stream", size: 4096 },
      { name: "events.jsonl", type: "", size: 2048 },
      { name: "docker-compose.yml", type: "application/x-yaml", size: 800 },
      { name: "messages", type: "", size: 65536 },
      { name: "syslog", type: "application/octet-stream", size: 128000 },
      { name: "dmesg", type: "", size: 10000 },
      { name: "messages.1", type: "", size: 42000 },
      { name: "stderr.out", type: "text/plain", size: 512 },
    ];

    for (const file of allowedLogs) {
      const res = classifyAttachmentFile(file);
      assert.equal(
        res.kind,
        "text_log",
        `expected ${file.name} to classify as text_log`
      );
    }
  });

  it("enforces 10 MiB log preflight cap and rejects empty files & binaries/archives/docs", () => {
    const exactLimit = classifyAttachmentFile({
      name: "big.log",
      type: "text/plain",
      size: MAX_LOG_FILE_BYTES,
    });
    assert.equal(exactLimit.kind, "text_log");

    const overLimit = classifyAttachmentFile({
      name: "huge.log",
      type: "text/plain",
      size: MAX_LOG_FILE_BYTES + 1,
    });
    assert.equal(overLimit.kind, "rejected");
    if (overLimit.kind === "rejected") {
      assert.equal(overLimit.code, "log_too_large");
      assert.match(overLimit.reason, /10 MiB/);
    }

    const empty = classifyAttachmentFile({
      name: "empty.log",
      type: "text/plain",
      size: 0,
    });
    assert.equal(empty.kind, "rejected");
    if (empty.kind === "rejected") {
      assert.equal(empty.code, "empty_file");
    }

    const blocked = [
      { name: "bundle.zip", type: "application/zip", size: 1024 },
      { name: "logs.tar.gz", type: "application/gzip", size: 1024 },
      { name: "report.pdf", type: "application/pdf", size: 1024 },
      { name: "sheet.xlsx", type: "", size: 1024 },
      { name: "agent.exe", type: "application/x-msdownload", size: 1024 },
      { name: "clip.mp4", type: "video/mp4", size: 1024 },
    ];
    for (const file of blocked) {
      const res = classifyAttachmentFile(file);
      assert.equal(
        res.kind,
        "rejected",
        `expected ${file.name} to be rejected`
      );
      if (res.kind === "rejected") {
        assert.equal(res.code, "unsupported_type");
      }
    }
  });

  it("returns appropriate accept attribute strings for vision vs non-vision models", () => {
    assert.equal(getAttachmentFileAccept(true), UNIFIED_ATTACHMENT_ACCEPT);
    assert.equal(getAttachmentFileAccept(false), LOG_FILE_ACCEPT);
    assert.ok(UNIFIED_ATTACHMENT_ACCEPT.includes("image/png"));
    assert.ok(UNIFIED_ATTACHMENT_ACCEPT.includes(".log"));
    assert.equal(LOG_FILE_ACCEPT.includes("image/png"), false);
  });

  it("extracts extensions cleanly including rotated logs and extensionless files", () => {
    assert.equal(extractFileExtension("syslog"), "");
    assert.equal(extractFileExtension("/var/log/messages"), "");
    assert.equal(extractFileExtension("messages.1"), ".log");
    assert.equal(extractFileExtension("alert.LOG"), ".log");
    assert.equal(extractFileExtension(".env"), ".env");
  });
});

describe("workbench attachmentUpload — Paste-to-File thresholds and helpers", () => {
  it("triggers Paste-to-File strictly above 4000 chars or 80 lines", () => {
    assert.equal(shouldConvertPasteToLogFile(""), false);
    assert.equal(
      shouldConvertPasteToLogFile("a".repeat(PASTE_TO_FILE_CHAR_THRESHOLD)),
      false
    );
    assert.equal(
      shouldConvertPasteToLogFile("a".repeat(PASTE_TO_FILE_CHAR_THRESHOLD + 1)),
      true
    );

    const eightyLines = Array.from(
      { length: PASTE_TO_FILE_LINE_THRESHOLD },
      (_, i) => `line ${i + 1}`
    ).join("\n");
    assert.equal(countTextLines(eightyLines), 80);
    assert.equal(shouldConvertPasteToLogFile(eightyLines), false);

    const eightyOneLines = `${eightyLines}\nline 81`;
    assert.equal(countTextLines(eightyOneLines), 81);
    assert.equal(shouldConvertPasteToLogFile(eightyOneLines), true);

    // CRLF line endings counted accurately
    const crlf81 = Array.from({ length: 81 }, (_, i) => `l${i}`).join("\r\n");
    assert.equal(countTextLines(crlf81), 81);
    assert.equal(shouldConvertPasteToLogFile(crlf81), true);
  });

  it("formats pasted-YYYYMMDD-HHmmss.log virtual filenames and File objects", () => {
    const dt = new Date(2026, 11, 28, 9, 5, 7);
    assert.equal(formatPastedLogFilename(dt), "pasted-20261228-090507.log");

    const file = createPastedLogFile("ERROR boom\nstack trace", dt);
    assert.equal(file.name, "pasted-20261228-090507.log");
    assert.ok(file.type.startsWith("text/plain"));
    assert.ok(file.size > 0);
  });

  it("identifies log attachments and formats non-UTF-8 encoding badges", () => {
    assert.equal(
      isLogAttachment({ kind: "text_log", mime_type: "text/plain" }),
      true
    );
    assert.equal(
      isLogAttachment({ kind: "image", mime_type: "image/png" }),
      false
    );
    assert.equal(isLogAttachment({ mime_type: "text/plain; charset=utf-8" }), true);
    assert.equal(isLogAttachment({ mime_type: "image/png" }), false);

    assert.equal(formatLogEncodingBadge("utf-8"), null);
    assert.equal(formatLogEncodingBadge("UTF-8"), null);
    assert.equal(formatLogEncodingBadge("gb18030"), "GB18030→UTF-8");
    assert.equal(formatLogEncodingBadge("utf-16le"), "UTF-16LE→UTF-8");
  });
});
