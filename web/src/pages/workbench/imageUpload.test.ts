import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  CLIENT_MAX_EDGE_PX,
  CLIENT_PASSTHROUGH_MAX_BYTES,
  computeImageBoxSize,
  computeScaledDimensions,
  formatFileSizeBytes,
  runImageCompressionPipeline,
  SERVER_HARD_MAX_BYTES,
  shouldPassthroughOriginal,
  validateImageFileType,
} from "./imageUpload.ts";

describe("workbench imageUpload — MIME preflight & passthrough decisions", () => {
  it("accepts static PNG, JPEG, and WebP while rejecting SVG, GIF, and unsupported formats", () => {
    assert.deepEqual(validateImageFileType("image/png", "err.png"), {
      ok: true,
      mimeType: "image/png",
    });
    assert.deepEqual(validateImageFileType("image/jpeg", "photo.jpg"), {
      ok: true,
      mimeType: "image/jpeg",
    });
    assert.deepEqual(validateImageFileType("image/jpg", "photo.jpg"), {
      ok: true,
      mimeType: "image/jpeg",
    });
    assert.deepEqual(validateImageFileType("image/webp", "dash.webp"), {
      ok: true,
      mimeType: "image/webp",
    });
    // Fallback inference when OS omits MIME
    assert.deepEqual(validateImageFileType("", "terminal.PNG"), {
      ok: true,
      mimeType: "image/png",
    });

    const svgRes = validateImageFileType("image/svg+xml", "xss.svg");
    assert.equal(svgRes.ok, false);
    if (!svgRes.ok) assert.match(svgRes.error, /SVG/);

    const gifRes = validateImageFileType("image/gif", "anim.gif");
    assert.equal(gifRes.ok, false);
    if (!gifRes.ok) assert.match(gifRes.error, /GIF/);

    const htmlRes = validateImageFileType("text/html", "index.html");
    assert.equal(htmlRes.ok, false);
  });

  it("passes through originals when size <= 3.5 MiB AND max edge <= 2048px", () => {
    assert.equal(
      shouldPassthroughOriginal(CLIENT_PASSTHROUGH_MAX_BYTES, 1920, 1080),
      true
    );
    assert.equal(
      shouldPassthroughOriginal(1024 * 500, CLIENT_MAX_EDGE_PX, 1080),
      true
    );
    // High-noise 1080P PNG > 3.5 MiB must trigger compression pipeline
    assert.equal(
      shouldPassthroughOriginal(CLIENT_PASSTHROUGH_MAX_BYTES + 1, 1920, 1080),
      false
    );
    // 4K screenshot even under 3.5 MiB must trigger downscale pipeline
    assert.equal(shouldPassthroughOriginal(800 * 1024, 3840, 2160), false);
  });

  it("scales dimensions proportionally while respecting maxEdge", () => {
    assert.deepEqual(computeScaledDimensions(3840, 2160, 2048), {
      width: 2048,
      height: 1152,
    });
    assert.deepEqual(computeScaledDimensions(1080, 4096, 2048), {
      width: 540,
      height: 2048,
    });
    assert.deepEqual(computeScaledDimensions(1280, 720, 2048), {
      width: 1280,
      height: 720,
    });
  });
});

describe("workbench imageUpload — deterministic compression & WebP fallback pipeline", () => {
  it("skips encoding completely when within passthrough thresholds", async () => {
    let encodeCalls = 0;
    const res = await runImageCompressionPipeline<string>({
      origMime: "image/png",
      origWidth: 1920,
      origHeight: 1080,
      origSizeBytes: 1_200_000,
      encode: async () => {
        encodeCalls += 1;
        return null;
      },
    });
    assert.equal(res.ok, true);
    if (res.ok) {
      assert.equal(res.passthrough, true);
      assert.equal(res.width, 1920);
      assert.equal(res.height, 1080);
    }
    assert.equal(encodeCalls, 0);
  });

  it("preserves lossless PNG when 4K PNG scales to <= 3.5 MiB at 2048px", async () => {
    const calls: string[] = [];
    const res = await runImageCompressionPipeline<string>({
      origMime: "image/png",
      origWidth: 3840,
      origHeight: 2160,
      origSizeBytes: 2_800_000,
      encode: async (w, h, mime) => {
        calls.push(`${w}x${h}:${mime}`);
        return {
          sizeBytes: 1_400_000,
          actualMime: mime,
          payload: "png-blob",
        };
      },
    });
    assert.equal(res.ok, true);
    if (res.ok && !res.passthrough) {
      assert.equal(res.mimeType, "image/png");
      assert.equal(res.width, 2048);
      assert.equal(res.height, 1152);
    }
    assert.deepEqual(calls, ["2048x1152:image/png"]);
  });

  it("rejects silent browser WebP->PNG fallback and falls through cleanly to JPEG", async () => {
    const calls: string[] = [];
    const res = await runImageCompressionPipeline<string>({
      origMime: "image/png",
      origWidth: 1920,
      origHeight: 1080,
      origSizeBytes: 4_200_000, // > 3.5 MiB
      encode: async (w, h, mime, quality) => {
        calls.push(`${w}x${h}:${mime}:${quality ?? "none"}`);
        if (mime === "image/png") {
          return {
            sizeBytes: 4_100_000,
            actualMime: "image/png",
            payload: "big-png",
          };
        }
        if (mime === "image/webp") {
          // Simulate browser without WebP encoder silently returning image/png
          return {
            sizeBytes: 3_000_000,
            actualMime: "image/png",
            payload: "fake-webp-is-png",
          };
        }
        return {
          sizeBytes: 1_100_000,
          actualMime: "image/jpeg",
          payload: "good-jpeg",
        };
      },
    });

    assert.equal(res.ok, true);
    if (res.ok && !res.passthrough) {
      assert.equal(res.mimeType, "image/jpeg");
      assert.equal(res.payload, "good-jpeg");
      assert.equal(res.sizeBytes, 1_100_000);
    }
    assert.deepEqual(calls, [
      "1920x1080:image/png:none",
      "1920x1080:image/webp:0.9",
      "1920x1080:image/jpeg:0.9",
    ]);
  });

  it("steps down quality and edge size until <= 3.5 MiB, and fails explicitly if still > 5 MiB", async () => {
    // Case A: succeeds at 1600px JPEG 0.85
    const stepRes = await runImageCompressionPipeline<string>({
      origMime: "image/jpeg",
      origWidth: 2560,
      origHeight: 1440,
      origSizeBytes: 4_800_000,
      encode: async (w, _h, mime, quality) => {
        if (mime === "image/webp") {
          return { sizeBytes: 4_500_000, actualMime: "image/webp", payload: "w" };
        }
        if (w <= 1600 && (quality ?? 1) <= 0.85) {
          return { sizeBytes: 2_200_000, actualMime: "image/jpeg", payload: "ok-1600" };
        }
        return { sizeBytes: 4_200_000, actualMime: "image/jpeg", payload: "big-j" };
      },
    });
    assert.equal(stepRes.ok, true);
    if (stepRes.ok && !stepRes.passthrough) {
      assert.equal(stepRes.width, 1600);
      assert.equal(stepRes.payload, "ok-1600");
    }

    // Case B: every candidate stays above 5 MiB hard cap -> explicit failure
    const failRes = await runImageCompressionPipeline<string>({
      origMime: "image/jpeg",
      origWidth: 4000,
      origHeight: 3000,
      origSizeBytes: 9_000_000,
      encode: async (_w, _h, mime) => ({
        sizeBytes: SERVER_HARD_MAX_BYTES + 1024,
        actualMime: mime,
        payload: "still-huge",
      }),
    });
    assert.equal(failRes.ok, false);
    if (!failRes.ok) {
      assert.match(failRes.error, /5 MiB/);
    }
  });
});

describe("workbench imageUpload — zero-CLS computeImageBoxSize", () => {
  it("clamps landscape, portrait, tiny, ultra-wide, and invalid dimensions deterministically", () => {
    // 1920x1080 -> maxWidth 360, proportional height 203
    const landscape = computeImageBoxSize(1920, 1080);
    assert.equal(landscape.width, 360);
    assert.equal(landscape.height, 203);

    // 1080x1920 -> maxHeight 280, proportional width 158
    const portrait = computeImageBoxSize(1080, 1920);
    assert.equal(portrait.width, 158);
    assert.equal(portrait.height, 280);

    // 40x40 tiny icon -> scaled up to minimum 80x80
    const tiny = computeImageBoxSize(40, 40);
    assert.equal(tiny.width, 80);
    assert.equal(tiny.height, 80);

    // Extreme ultra-wide banner -> width 360, height clamped to min 80
    const banner = computeImageBoxSize(2400, 100);
    assert.equal(banner.width, 360);
    assert.equal(banner.height, 80);

    // Invalid / zero metadata -> safe fallback 240x180
    const invalid = computeImageBoxSize(0, -10);
    assert.equal(invalid.width, 240);
    assert.equal(invalid.height, 180);
  });

  it("formats human-readable byte sizes", () => {
    assert.equal(formatFileSizeBytes(512), "512 B");
    assert.equal(formatFileSizeBytes(412 * 1024), "412 KB");
    assert.equal(formatFileSizeBytes(2.5 * 1024 * 1024), "2.50 MB");
  });
});
